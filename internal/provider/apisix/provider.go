// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package apisix

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	adctypes "github.com/apache/apisix-ingress-controller/api/adc"
	"github.com/apache/apisix-ingress-controller/api/v1alpha1"
	apiv2 "github.com/apache/apisix-ingress-controller/api/v2"
	"github.com/apache/apisix-ingress-controller/internal/adc/cache"
	adcclient "github.com/apache/apisix-ingress-controller/internal/adc/client"
	"github.com/apache/apisix-ingress-controller/internal/adc/translator"
	"github.com/apache/apisix-ingress-controller/internal/controller/label"
	"github.com/apache/apisix-ingress-controller/internal/controller/status"
	"github.com/apache/apisix-ingress-controller/internal/manager/readiness"
	"github.com/apache/apisix-ingress-controller/internal/provider"
	"github.com/apache/apisix-ingress-controller/internal/provider/common"
	"github.com/apache/apisix-ingress-controller/internal/types"
	"github.com/apache/apisix-ingress-controller/internal/utils"
	pkgmetrics "github.com/apache/apisix-ingress-controller/pkg/metrics"
)

const (
	ProviderTypeAPISIX = "apisix"

	RetryBaseDelay = 1 * time.Second
	RetryMaxDelay  = 1000 * time.Second

	MinSyncPeriod = 1 * time.Second
)

// pluginSource says whose global_rules and plugin_metadata a translate result carries.
type pluginSource int

const (
	pluginsNone pluginSource = iota
	// pluginsFromGatewayProxy is GatewayProxy.Spec.Plugins and .PluginMetadata, owned by
	// each target config's GatewayProxy rather than the Gateway or IngressClass that was
	// reconciled.
	pluginsFromGatewayProxy
	// pluginsFromResource is the reconciled resource's own global rules.
	pluginsFromResource
)

// apisixProvider owns AIC's own view of what should be live: which Kubernetes resource
// targets which GatewayProxy config (configManager) and the merged, translated resource
// snapshot per config (store). It builds the input the adc client package needs and hands
// it over on every call; the client package holds none of this state itself.
type apisixProvider struct {
	provider.Options
	sync.Mutex

	translator *translator.Translator

	store         *cache.Store
	configManager *common.ConfigManager[types.NamespacedNameKind, adctypes.Config]
	debugProvider *common.ADCDebugProvider

	// syncLocks serializes, per cacheKey, reading that GatewayProxy's current resource
	// snapshot together with pushing it
	syncLocks *keyedMutex

	// standaloneSyncer owns apisix-standalone's ADC diff-baseline recovery: the
	// BypassCache decision, the one retry for a stale conf_version, and the per-term
	// record of which cacheKeys it has rebuilt. Unused for every other backend type.
	standaloneSyncer *adcclient.StandaloneSyncer

	updater status.Updater
	// resourceFailures holds which non-GatewayProxy resources currently have a sync
	// error recorded, so the next round that stops seeing one can clear it. GatewayProxy
	// keeps no such history: see updateStatusFromSyncResults.
	resourceFailures map[types.NamespacedNameKind][]string

	readier readiness.ReadinessManager

	syncCh chan struct{}

	client *adcclient.Client
	log    logr.Logger

	etcdServingLabeled bool
	started            atomic.Bool

	// pingSIXGraphPushed records that this process has successfully pushed a
	// merged PingSIX graph (non-empty, or an explicitly cleared empty one);
	// pingSIXGraphEmpty records that the last pushed graph was that cleared
	// empty one. Both are only touched from syncPingSIX while holding
	// syncLocks["pingsix"], which serializes merged syncs with
	// immediate-deletion syncs, so they need no separate lock.
	pingSIXGraphPushed bool
	pingSIXGraphEmpty  bool
	// healthyFn overrides client.Healthy in tests when non-nil.
	healthyFn func() bool
}

func New(log logr.Logger, updater status.Updater, readier readiness.ReadinessManager, opts ...provider.Option) (provider.Provider, error) {
	o := provider.Options{}
	o.ApplyOptions(opts)
	if o.DefaultBackendMode == "" {
		o.DefaultBackendMode = ProviderTypeAPISIX
	}

	logger := log.WithName("provider")

	cli, err := adcclient.New(logger, o.DefaultBackendMode, o.SyncTimeout)
	if err != nil {
		return nil, err
	}

	store := cache.NewStore(logger)
	configManager := common.NewConfigManager[types.NamespacedNameKind, adctypes.Config]()

	return &apisixProvider{
		client:           cli,
		store:            store,
		configManager:    configManager,
		debugProvider:    common.NewADCDebugProvider(store, configManager),
		syncLocks:        newKeyedMutex(),
		standaloneSyncer: adcclient.NewStandaloneSyncer(cli, logger),
		Options:          o,
		translator:       translator.NewTranslatorForProvider(log, o.ListenerPortMatchMode, o.DefaultBackendMode),
		updater:          updater,
		readier:          readier,
		syncCh:           make(chan struct{}, 1),
		log:              logger,
	}, nil
}

func (d *apisixProvider) Register(pathPrefix string, mux *http.ServeMux) {
	d.debugProvider.SetupHandler(pathPrefix, mux)
}

func (d *apisixProvider) Update(ctx context.Context, tctx *provider.TranslateContext, obj client.Object) error {
	d.log.V(1).Info("updating object", "object", utils.NamespacedNameKind(obj))
	var (
		result        *translator.TranslateResult
		resourceTypes []string
		plugins       pluginSource
		err           error
	)

	rk := utils.NamespacedNameKind(obj)

	switch t := obj.(type) {
	case *gatewayv1.HTTPRoute:
		result, err = d.translator.TranslateHTTPRoute(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeService)
	case *gatewayv1.TCPRoute:
		result, err = d.translator.TranslateTCPRoute(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeService)
	case *gatewayv1.UDPRoute:
		result, err = d.translator.TranslateUDPRoute(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeService)
	case *gatewayv1.TLSRoute:
		result, err = d.translator.TranslateTLSRoute(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeService)
	case *gatewayv1.GRPCRoute:
		result, err = d.translator.TranslateGRPCRoute(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeService)
	case *gatewayv1.Gateway:
		result, err = d.translator.TranslateGateway(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeSSL)
		plugins = pluginsFromGatewayProxy
	case *networkingv1.Ingress:
		result, err = d.translator.TranslateIngress(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeService, adctypes.TypeSSL)
	case *v1alpha1.Consumer: // PingSIX does not support Consumer
		result, err = d.translator.TranslateConsumerV1alpha1(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeConsumer)
	case *networkingv1.IngressClass:
		result, err = d.translator.TranslateIngressClass(tctx, t.DeepCopy())
		plugins = pluginsFromGatewayProxy
	case *apiv2.ApisixRoute:
		result, err = d.translator.TranslateApisixRoute(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeService)
	case *apiv2.ApisixGlobalRule:
		result, err = d.translator.TranslateApisixGlobalRule(tctx, t.DeepCopy())
		plugins = pluginsFromResource
	case *apiv2.ApisixTls:
		result, err = d.translator.TranslateApisixTls(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeSSL)
	case *apiv2.ApisixConsumer: // PingSIX does not support ApisixConsumer
		result, err = d.translator.TranslateApisixConsumer(tctx, t.DeepCopy())
		resourceTypes = append(resourceTypes, adctypes.TypeConsumer)
	case *v1alpha1.GatewayProxy:
		return d.updateConfigForGatewayProxy(tctx, t)
	}
	if err != nil {
		return err
	}
	if result == nil {
		return nil
	}

	configs, err := d.buildConfig(tctx, rk)
	if err != nil {
		return err
	}

	if len(configs) == 0 {
		return nil
	}

	defer d.syncNotify()

	resources := &adctypes.Resources{
		GlobalRules:    result.GlobalRules,
		PluginMetadata: result.PluginMetadata,
		Services:       result.Services,
		SSLs:           result.SSL,
		Consumers:      result.Consumers,
	}
	labels := label.GenLabel(obj)
	d.log.V(1).Info("updating config", "resourceKey", rk, "configs", configs, "resourceTypes", resourceTypes)

	return d.applyResourceState(rk, configs, resourceTypes, resources, labels, plugins)
}

func (d *apisixProvider) Delete(ctx context.Context, obj client.Object) error {
	d.log.V(1).Info("deleting object", "object", utils.NamespacedNameKind(obj))

	var (
		resourceTypes []string
		labels        map[string]string
		plugins       pluginSource
		// IngressClass deletion clears its config; Gateways can share a config.
		wholeConfig   bool
		immediateSync bool
	)
	switch obj.(type) {
	case *gatewayv1.HTTPRoute, *apiv2.ApisixRoute, *gatewayv1.GRPCRoute, *gatewayv1.TCPRoute, *gatewayv1.UDPRoute, *gatewayv1.TLSRoute:
		resourceTypes = append(resourceTypes, adctypes.TypeService)
		labels = label.GenLabel(obj)
	case *gatewayv1.Gateway:
		resourceTypes = append(resourceTypes, adctypes.TypeSSL)
		labels = label.GenLabel(obj)
		plugins = pluginsFromGatewayProxy
		immediateSync = true
	case *networkingv1.IngressClass:
		wholeConfig = true
		immediateSync = true
	case *networkingv1.Ingress:
		resourceTypes = append(resourceTypes, adctypes.TypeService, adctypes.TypeSSL)
		labels = label.GenLabel(obj)
	case *v1alpha1.Consumer: // PingSIX does not support Consumer
		resourceTypes = append(resourceTypes, adctypes.TypeConsumer)
		labels = label.GenLabel(obj)
	case *apiv2.ApisixGlobalRule:
		plugins = pluginsFromResource
		labels = label.GenLabel(obj)
	case *apiv2.ApisixTls:
		resourceTypes = append(resourceTypes, adctypes.TypeSSL)
		labels = label.GenLabel(obj)
	case *apiv2.ApisixConsumer: // PingSIX does not support ApisixConsumer
		resourceTypes = append(resourceTypes, adctypes.TypeConsumer)
		labels = label.GenLabel(obj)
	}
	nnk := utils.NamespacedNameKind(obj)

	removed, err := d.removeResourceState(nnk, resourceTypes, labels, plugins, wholeConfig)
	if err != nil {
		return err
	}
	// Push deletions immediately even when the deleted resource was the last
	// source of a config and no scheduled sync will pick it up.
	if immediateSync {
		if d.isPingSIX() {
			if err := d.sync(ctx); err != nil {
				d.log.Error(err, "failed to sync deleted config")
			}
		} else {
			d.syncEvictedConfigsNow(ctx, removed)
		}
		return nil
	}
	// Syncing pushes the whole store to every data plane. Objects this controller never
	// configured delete nothing, and reconciles for them are frequent, so notify only
	// when the store actually changed.
	if len(removed) > 0 {
		d.syncNotify()
	}
	return nil
}

// applyResourceState upserts a resource's config associations and its contribution to each
// target config's cached resource snapshot, the AIC-side bookkeeping the adc client
// package no longer holds itself.
func (d *apisixProvider) applyResourceState(
	rk types.NamespacedNameKind,
	configs map[types.NamespacedNameKind]adctypes.Config,
	resourceTypes []string,
	resources *adctypes.Resources,
	labels map[string]string,
	plugins pluginSource,
) error {
	d.Lock()
	defer d.Unlock()

	evicted := d.configManager.Update(rk, configs)
	if err := d.evictFromStore(rk, evicted, resourceTypes, labels, plugins); err != nil {
		return err
	}
	for gatewayProxy, cfg := range configs {
		if len(resourceTypes) > 0 {
			if err := d.store.Insert(cfg.Name, resourceTypes, resources, labels); err != nil {
				return fmt.Errorf("store insert failed for config %s: %w", cfg.Name, err)
			}
		}
		switch plugins {
		case pluginsNone:
			// Most resource kinds carry no global_rules or plugin_metadata at all.
		case pluginsFromGatewayProxy:
			if err := d.store.SetGlobalRules(cfg.Name, gatewayProxy, resources.GlobalRules); err != nil {
				return fmt.Errorf("store global rules failed for config %s: %w", cfg.Name, err)
			}
			if err := d.store.SetPluginMetadata(cfg.Name, resources.PluginMetadata); err != nil {
				return fmt.Errorf("store plugin metadata failed for config %s: %w", cfg.Name, err)
			}
		case pluginsFromResource:
			if err := d.store.SetGlobalRules(cfg.Name, rk, resources.GlobalRules); err != nil {
				return fmt.Errorf("store global rules failed for config %s: %w", cfg.Name, err)
			}
		}
	}
	return nil
}

// removeResourceState forgets a resource's config associations and evicts its contribution
// from each config it used to reference, returning those configs so an immediate-push
// caller (see syncEvictedConfigsNow) knows what to push right away. wholeConfig wipes each
// of those configs entirely instead.
func (d *apisixProvider) removeResourceState(
	rk types.NamespacedNameKind,
	resourceTypes []string,
	labels map[string]string,
	plugins pluginSource,
	wholeConfig bool,
) (map[types.NamespacedNameKind]adctypes.Config, error) {
	d.Lock()
	defer d.Unlock()

	evicted := d.configManager.Get(rk)
	d.configManager.Delete(rk)
	if wholeConfig {
		for _, cfg := range evicted {
			d.store.DeleteAll(cfg.Name)
		}
		return evicted, nil
	}
	if err := d.evictFromStore(rk, evicted, resourceTypes, labels, plugins); err != nil {
		return nil, err
	}
	return evicted, nil
}

// evictFromStore deletes rk's contribution from each of the given configs' cached
// snapshots. global_rules and plugin_metadata sourced from a GatewayProxy belong to that
// GatewayProxy's own config and are left in place until no Gateway or IngressClass
// references it any more. Callers must already hold d.Lock.
func (d *apisixProvider) evictFromStore(
	rk types.NamespacedNameKind,
	configs map[types.NamespacedNameKind]adctypes.Config,
	resourceTypes []string,
	labels map[string]string,
	plugins pluginSource,
) error {
	for gatewayProxy, cfg := range configs {
		if err := d.store.Delete(cfg.Name, resourceTypes, labels); err != nil {
			return fmt.Errorf("store delete failed for config %s: %w", cfg.Name, err)
		}
		owner := rk
		switch {
		case plugins == pluginsFromGatewayProxy && !d.configManager.HasResource(gatewayProxy, isGatewayProxyReferrer):
			owner = gatewayProxy
			if err := d.store.SetPluginMetadata(cfg.Name, nil); err != nil {
				return fmt.Errorf("store plugin metadata failed for config %s: %w", cfg.Name, err)
			}
		case plugins != pluginsFromResource:
			continue
		}
		if err := d.store.SetGlobalRules(cfg.Name, owner, nil); err != nil {
			return fmt.Errorf("store global rules failed for config %s: %w", cfg.Name, err)
		}
	}
	return nil
}

func isGatewayProxyReferrer(rk types.NamespacedNameKind) bool {
	return rk.Kind == types.KindGateway || rk.Kind == types.KindIngressClass
}

// syncConfigNow reads name's current data (via build, called only once this cacheKey's
// lock is actually held) and pushes it, one atomic read-then-push step per cacheKey, so
// whichever caller is granted the lock decides what to push only once it holds it: nothing
// it sends can already be stale relative to whatever the other caller committed to the
// store before losing the race for the same key. See keyedMutex.
//
// A nil result means build itself failed before anything could be dispatched to the data
// plane: this round never actually reached pushConfig for this cacheKey, and the caller
// should leave its status untouched rather than treat the absence of an execution error
// as success. A non-nil result, empty or not, means pushConfig actually ran.
func (d *apisixProvider) syncConfigNow(
	ctx context.Context,
	name string,
	build func() (adcclient.SyncInput, error),
) (result *types.ADCExecutionErrors, err error) {
	unlock := d.syncLocks.Lock(name)
	defer unlock()

	input, err := build()
	if err != nil {
		return nil, err
	}
	execErrs := d.pushConfig(ctx, input)
	if len(execErrs.Errors) > 0 {
		return &execErrs, execErrs
	}
	return &execErrs, nil
}

// pushConfig sends input to its data plane and shapes whatever failed into the form
// status reporting consumes. apisix-standalone goes through standaloneSyncer, which may
// rebuild ADC's diff baseline and retry once; every other backend type is a single
// one-shot push through the adc client, which never retries.
//
// Metrics are recorded here, once per call, around whichever of those two logical syncs
// ran: the adc client itself records nothing, since a caller that retries may drive it
// more than once for what is, from the outside, one sync attempt, and only this layer
// knows when that attempt is actually over.
func (d *apisixProvider) pushConfig(ctx context.Context, input adcclient.SyncInput) types.ADCExecutionErrors {
	backend := input.Config.BackendType
	if backend == "" {
		backend = d.DefaultBackendMode
	}

	if backend != adcclient.BackendAPISIXStandalone && backend != adcclient.BackendPingSIX {
		// Scope both regular syncs and empty-config cleanup to controller-owned resources;
		// standalone replaces the whole configuration and pingsix owns its embedded
		// etcd-adapter exclusively, so neither needs a managed-by selector.
		// ADC does not apply label selectors to global rules or plugin metadata.
		input.Labels = maps.Clone(input.Labels)
		if input.Labels == nil {
			input.Labels = make(map[string]string)
		}
		input.Labels[label.LabelManagedBy] = label.LabelManagedByValue
	}

	startTime := time.Now()
	resourceType := strings.Join(input.ResourceTypes, ",")
	if resourceType == "" {
		resourceType = "all"
	}

	var errs []error
	if backend == adcclient.BackendAPISIXStandalone {
		errs = d.standaloneSyncer.Sync(ctx, input)
	} else if err := d.client.Sync(ctx, input); err != nil {
		errs = []error{err}
	}

	status := adctypes.StatusSuccess
	if len(errs) > 0 {
		status = "failure"
		errorType := "unknown"
		var addrErr types.ADCExecutionServerAddrError
		if errors.As(errs[len(errs)-1], &addrErr) {
			errorType = "sync_failed"
		}
		pkgmetrics.RecordExecutionError(input.Name, errorType)
	}
	pkgmetrics.RecordSyncDuration(input.Name, resourceType, status, time.Since(startTime).Seconds())

	var execErrs types.ADCExecutionErrors
	for _, err := range errs {
		execErrs.Errors = append(execErrs.Errors, toADCExecutionError(input.Name, err))
	}
	return execErrs
}

// toADCExecutionError shapes one sync error into the per-config form status reporting
// consumes. A parsed per-server error travels through with its structured detail intact;
// anything else becomes a bare message.
func toADCExecutionError(name string, err error) types.ADCExecutionError {
	var addrErr types.ADCExecutionServerAddrError
	if errors.As(err, &addrErr) {
		return types.ADCExecutionError{Name: name, FailedErrors: []types.ADCExecutionServerAddrError{addrErr}}
	}
	return types.ADCExecutionError{Name: name, FailedErrors: []types.ADCExecutionServerAddrError{{Err: err.Error()}}}
}

// syncEvictedConfigsNow pushes the remaining snapshot immediately after deleting
// a Gateway or IngressClass. Read it under the sync lock so a concurrent update
// cannot be overwritten by a stale snapshot or an unconditional empty push.
func (d *apisixProvider) syncEvictedConfigsNow(
	ctx context.Context,
	configs map[types.NamespacedNameKind]adctypes.Config,
) {
	for _, cfg := range configs {
		_, err := d.syncConfigNow(ctx, cfg.Name, func() (adcclient.SyncInput, error) {
			resources, err := d.store.GetResources(cfg.Name)
			if err != nil {
				return adcclient.SyncInput{}, err
			}
			return adcclient.SyncInput{
				Name:      cfg.Name,
				Config:    cfg,
				Resources: resources,
			}, nil
		})
		if err != nil {
			d.log.Error(err, "failed to sync deleted config", "config", cfg)
		}
	}
}

func (d *apisixProvider) buildConfig(tctx *provider.TranslateContext, nnk types.NamespacedNameKind) (map[types.NamespacedNameKind]adctypes.Config, error) {
	configs := make(map[types.NamespacedNameKind]adctypes.Config, len(tctx.ResourceParentRefs[nnk]))
	for _, gp := range tctx.GatewayProxies {
		config, err := d.translator.TranslateGatewayProxyToConfigForProvider(tctx, &gp, d.DefaultResolveEndpoints, d.DefaultBackendMode)
		if err != nil {
			return nil, err
		}
		configs[utils.NamespacedNameKind(&gp)] = *config
	}
	return configs, nil
}

func (d *apisixProvider) Start(ctx context.Context) error {
	d.started.Store(true)
	// Start only runs once this pod has won the election. Start leader-only
	// backends (the embedded etcd adapter in pingsix mode) before anything
	// can sync against them; a no-op for the HTTP ADC executor.
	d.log.Info("starting provider (leader), ensuring backend started")
	if err := d.client.EnsureStarted(); err != nil {
		return err
	}

	// Start only runs once this pod has won the election, and a leadership change is the
	// one thing that leaves the ADC sidecar holding a baseline from an earlier term: it
	// survives the manager container, the configuration it was derived from does not.
	// Rebuild every baseline from the data plane before syncing from it.
	d.standaloneSyncer.InvalidateBaselines()

	d.log.Info("starting provider, waiting for readiness")
	d.readier.WaitReady(ctx, 5*time.Minute)
	d.log.Info("Ready detected, starting sync loop")

	retrier := common.NewRetrier(common.NewExponentialBackoff(RetryBaseDelay, RetryMaxDelay))

	// Immediate first sync so the etcd adapter is populated before we advertise
	// ourselves via the etcd-serving label / readyz. A failure must enter the
	// retry loop immediately instead of waiting for the hourly sync period.
	if err := d.sync(ctx); err != nil {
		d.log.Error(err, "initial sync failed")
		retrier.Next()
	} else {
		d.promoteEtcdServing(ctx)
	}

	initalSyncDelay := d.InitSyncDelay
	if initalSyncDelay > 0 {
		time.AfterFunc(initalSyncDelay, d.syncNotify)
	}

	syncPeriod := d.SyncPeriod
	if syncPeriod < MinSyncPeriod {
		syncPeriod = MinSyncPeriod
	}
	ticker := time.NewTicker(syncPeriod)
	defer ticker.Stop()
	healthTicker := time.NewTicker(10 * time.Second)
	defer healthTicker.Stop()
	// Edge-trigger for the health watch below: notify once when the backend
	// turns unhealthy, then stay quiet until it recovers. Notifying on every
	// tick would cap the retrier's exponential backoff at the tick interval.
	unhealthyNotified := false

	for {
		select {
		case <-d.syncCh:
		case <-ticker.C:
		case <-retrier.C():
		case <-healthTicker.C:
			if d.isPingSIX() {
				if healthy := d.backendHealthy(); !healthy && !unhealthyNotified {
					unhealthyNotified = true
					if d.etcdServingLabeled {
						d.log.Info("pingsix backend unhealthy; removing etcd-serving label and scheduling resync")
						d.demoteEtcdServing(ctx)
					} else {
						d.log.Info("pingsix backend unhealthy; scheduling resync")
					}
					d.syncNotify()
				} else if healthy {
					unhealthyNotified = false
				}
			}
			continue
		case <-ctx.Done():
			retrier.Reset()
			d.demoteEtcdServing(context.Background())
			// Gracefully shut down the ADC client (closes etcd adapter in pingsix mode).
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := d.client.Close(shutdownCtx); err != nil {
				d.log.Error(err, "failed to close ADC client")
			}
			cancel()
			return nil
		}
		if err := d.sync(ctx); err != nil {
			d.log.Error(err, "failed to sync")
			retrier.Next()
		} else {
			retrier.Reset()
			d.promoteEtcdServing(ctx)
		}
	}
}

func (d *apisixProvider) isPingSIX() bool {
	return d.DefaultBackendMode == adcclient.BackendPingSIX
}

// pingSIXMergedSyncName labels the single merged-graph push that represents
// every GatewayProxy config in pingsix mode. Using one synthetic name (rather
// than whichever config sorts first) keeps sync metrics honest; per-config
// status attribution is restored by execErrsForConfig at fan-out time.
const pingSIXMergedSyncName = "pingsix-merged"

func mergePingSIXResources(merged, add *adctypes.Resources) error {
	if add == nil {
		return nil
	}
	merged.Services = append(merged.Services, add.Services...)
	merged.SSLs = append(merged.SSLs, add.SSLs...)
	merged.Consumers = append(merged.Consumers, add.Consumers...)
	merged.ConsumerGroups = append(merged.ConsumerGroups, add.ConsumerGroups...)
	if len(add.GlobalRules) > 0 {
		if merged.GlobalRules == nil {
			merged.GlobalRules = make(adctypes.GlobalRule)
		}
		for name, cfg := range add.GlobalRules {
			if existing, ok := merged.GlobalRules[name]; ok && !reflect.DeepEqual(existing, cfg) {
				return fmt.Errorf("global rule plugin %q is configured differently by multiple GatewayProxies", name)
			}
			merged.GlobalRules[name] = cfg
		}
	}
	if len(add.PluginMetadata) > 0 {
		if merged.PluginMetadata == nil {
			merged.PluginMetadata = make(adctypes.PluginMetadata)
		}
		for name, cfg := range add.PluginMetadata {
			if existing, ok := merged.PluginMetadata[name]; ok && !reflect.DeepEqual(existing, cfg) {
				return fmt.Errorf("plugin_metadata %q is configured differently by multiple GatewayProxies", name)
			}
			merged.PluginMetadata[name] = cfg
		}
	}
	return nil
}

// syncPingSIX pushes the union of every GatewayProxy config as one graph.
// PingSIX has a single configuration store per data plane, so syncing each
// config separately would make each round delete the previous config's
// resources.
func (d *apisixProvider) syncPingSIX(ctx context.Context) error {
	configMap := d.configManager.List()
	configs := make([]adctypes.Config, 0, len(configMap))
	for _, cfg := range configMap {
		configs = append(configs, cfg)
	}
	sort.Slice(configs, func(i, j int) bool { return configs[i].Name < configs[j].Name })

	// Serialize the merged read+push with immediate-deletion syncs. Taking the
	// lock before the empty-config check also serializes the graph-state flags
	// below against a concurrent merged sync.
	unlock := d.syncLocks.Lock("pingsix")
	defer unlock()

	if len(configs) == 0 {
		if !d.pingSIXGraphPushed || d.pingSIXGraphEmpty {
			// Cold start (or the graph is already cleared): do not touch the
			// store. Pushing an empty graph here would wipe a pre-existing
			// external-etcd graph on every leader restart that happens to sync
			// before the first GatewayProxy reconcile lands.
			if err := d.client.PublishSyncMarker(ctx); err != nil {
				return fmt.Errorf("publish sync barrier: %w", err)
			}
			d.client.MarkSynced()
			return nil
		}
		// The last GatewayProxy went away after a successful merged sync:
		// push the empty graph so its resources are actually removed from the
		// data plane instead of being served forever.
		execErrs := d.pushConfig(ctx, adcclient.SyncInput{
			Name:      pingSIXMergedSyncName,
			Config:    adctypes.Config{Name: pingSIXMergedSyncName, BackendType: adcclient.BackendPingSIX},
			Resources: &adctypes.Resources{},
		})
		if len(execErrs.Errors) > 0 {
			return execErrs
		}
		d.pingSIXGraphEmpty = true
		d.client.MarkSynced()
		return nil
	}

	d.Lock()
	merged := &adctypes.Resources{}
	var mergeErr error
	for _, cfg := range configs {
		resources, err := d.store.GetResources(cfg.Name)
		if err != nil {
			mergeErr = fmt.Errorf("failed to get resources from store for config %s: %w", cfg.Name, err)
			break
		}
		if err := mergePingSIXResources(merged, resources); err != nil {
			mergeErr = err
			break
		}
	}
	d.Unlock()

	results := map[string]types.ADCExecutionErrors{}
	if mergeErr != nil {
		for _, cfg := range configs {
			results[cfg.Name] = types.ADCExecutionErrors{Errors: []types.ADCExecutionError{
				toADCExecutionError(cfg.Name, types.ADCExecutionServerAddrError{
					ServerAddr: "pingsix",
					Err:        mergeErr.Error(),
				}),
			}}
		}
		d.updateStatusFromSyncResults(ctx, results)
		return mergeErr
	}

	execErrs := d.pushConfig(ctx, adcclient.SyncInput{
		Name:      pingSIXMergedSyncName,
		Config:    adctypes.Config{Name: pingSIXMergedSyncName, BackendType: adcclient.BackendPingSIX},
		Resources: merged,
	})
	for _, cfg := range configs {
		results[cfg.Name] = execErrsForConfig(execErrs, cfg.Name)
	}
	d.updateStatusFromSyncResults(ctx, results)
	if len(execErrs.Errors) > 0 {
		return execErrs
	}
	d.pingSIXGraphPushed = true
	d.pingSIXGraphEmpty = false
	d.client.MarkSynced()
	return nil
}

// execErrsForConfig re-labels a merged-graph push result with one GatewayProxy
// config's name, so every config's status reflects the same whole-graph
// outcome under its own identity.
func execErrsForConfig(src types.ADCExecutionErrors, configName string) types.ADCExecutionErrors {
	out := types.ADCExecutionErrors{
		Errors: make([]types.ADCExecutionError, 0, len(src.Errors)),
	}
	for _, e := range src.Errors {
		e.Name = configName
		out.Errors = append(out.Errors, e)
	}
	return out
}

// sync pushes every GatewayProxy AIC currently knows about, config by config, each one's
// current resource snapshot is only read once syncConfigNow actually holds that
// cacheKey's lock, so a slow round can never push a snapshot that was already stale by
// the time its turn came up. results collects one entry per config this round actually
// reached pushConfig for, success (a zero-value types.ADCExecutionErrors) or failure. A
// config whose build itself failed (a local error, before anything reached the data
// plane) is left out of results entirely and its status goes untouched this round,
// logged here rather than silently treated as either outcome; see
// updateStatusFromSyncResults for what results feeds into.
func (d *apisixProvider) sync(ctx context.Context) error {
	if d.isPingSIX() {
		return d.syncPingSIX(ctx)
	}
	configs := d.configManager.List()

	results := map[string]types.ADCExecutionErrors{}
	var errs []error
	for _, config := range configs {
		result, err := d.syncConfigNow(ctx, config.Name, func() (adcclient.SyncInput, error) {
			resources, err := d.store.GetResources(config.Name)
			if err != nil {
				return adcclient.SyncInput{}, fmt.Errorf("failed to get resources from store: %w", err)
			}
			return adcclient.SyncInput{Name: config.Name, Config: config, Resources: resources}, nil
		})
		if result == nil {
			d.log.Error(err, "failed to build sync input, leaving this GatewayProxy's status untouched this round", "config", config.Name)
			errs = append(errs, fmt.Errorf("config %s: %w", config.Name, err))
			continue
		}
		results[config.Name] = *result
		if err != nil {
			errs = append(errs, fmt.Errorf("config %s: %w", config.Name, err))
		}
	}

	d.updateStatusFromSyncResults(ctx, results)
	if len(errs) > 0 {
		return errors.Join(errs...)
	}

	// When no config pushed this round (e.g. zero configs), no per-config
	// barrier ran. Publish the sync barrier before MarkSynced so executor
	// readiness is never advertised ahead of the data plane having consumed
	// this round; consumers learn readiness from the etcd-serving label, not
	// from the barrier key itself. Both calls are no-ops for executors without
	// leader-aware state.
	if len(results) == 0 {
		if err := d.client.PublishSyncMarker(ctx); err != nil {
			return fmt.Errorf("publish sync barrier: %w", err)
		}
	}
	d.client.MarkSynced()
	return nil
}

func (d *apisixProvider) backendHealthy() bool {
	if d.healthyFn != nil {
		return d.healthyFn()
	}
	return d.client.Healthy()
}

func (d *apisixProvider) promoteEtcdServing(ctx context.Context) {
	if d.etcdServingLabeled || !d.backendHealthy() || d.client.UsesExternalEtcd() {
		return
	}
	if err := d.setEtcdServingLabel(ctx, true); err != nil {
		d.log.Error(err, "failed to promote etcd-serving label; will retry on next sync")
		return
	}
	d.etcdServingLabeled = true
}

func (d *apisixProvider) demoteEtcdServing(ctx context.Context) {
	if d.client.UsesExternalEtcd() {
		return
	}
	if err := d.setEtcdServingLabel(ctx, false); err != nil {
		d.log.Error(err, "failed to demote etcd-serving label; will retry")
		// Keep etcdServingLabeled true so subsequent demote attempts continue.
		return
	}
	d.etcdServingLabeled = false
}

// Healthy returns whether the provider's ADC client is healthy. It backs the
// manager's provider readiness check. Non-leader replicas of the pingsix
// provider never run Start; they must stay Ready so Deployment rollouts and
// follower availability work, with leader-only traffic gated by the
// etcd-serving pod label instead.
func (d *apisixProvider) Healthy() bool {
	if d.isPingSIX() && !d.started.Load() {
		return true
	}
	return d.backendHealthy()
}

func (d *apisixProvider) syncNotify() {
	select {
	case d.syncCh <- struct{}{}:
	default:
	}
}

func (d *apisixProvider) NeedLeaderElection() bool {
	return true
}

// updateConfigForGatewayProxy update config for all referrers of the GatewayProxy
func (d *apisixProvider) updateConfigForGatewayProxy(tctx *provider.TranslateContext, gp *v1alpha1.GatewayProxy) error {
	config, err := d.translator.TranslateGatewayProxyToConfigForProvider(tctx, gp, d.DefaultResolveEndpoints, d.DefaultBackendMode)
	if err != nil {
		return err
	}

	nnk := utils.NamespacedNameKind(gp)
	if config == nil {
		d.Lock()
		d.configManager.DeleteConfig(nnk)
		d.Unlock()
		return nil
	}

	referrers := tctx.GatewayProxyReferrers[utils.NamespacedName(gp)]
	d.Lock()
	d.configManager.SetConfigRefs(nnk, referrers)
	d.configManager.UpdateConfig(nnk, *config)
	d.Unlock()
	d.syncNotify()
	return nil
}
