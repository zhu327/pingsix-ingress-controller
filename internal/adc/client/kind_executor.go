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

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/api7/etcd-adapter/pkg/adapter"
	"github.com/go-logr/logr"
	clientv3 "go.etcd.io/etcd/client/v3"

	adctypes "github.com/apache/apisix-ingress-controller/api/adc"
	"github.com/apache/apisix-ingress-controller/internal/adc/kine"
	"github.com/apache/apisix-ingress-controller/internal/types"
	pkgmetrics "github.com/apache/apisix-ingress-controller/pkg/metrics"
)

const (
	// Default values for environment variables
	defaultEtcdAdapterAddr = "127.0.0.1:12379"
	defaultApisixKeyPrefix = "/apisix"

	// Environment variable names
	envEtcdAdapterAddr = "ETCD_ADAPTER_ADDR"
	envApisixKeyPrefix = "APISIX_KEY_PREFIX"

	// syncBarrierKey is an ingress-controller-internal etcd key used only as a
	// write barrier: after pushing events we wait until this key is readable so
	// the adapter has consumed the batch before we update local cache / mark
	// synced. It is NOT a PingSIX protocol. Empty-vs-not-ready for consumers is
	// solved by advertising the pod via ingress.pingsix.io/etcd-serving only
	// after a successful sync (see provider/apisix/etcd_serving.go).
	syncBarrierKey = ".ingress_sync_barrier"

	// adapterEventTimeout is the maximum time to wait for the adapter to consume events.
	adapterEventTimeout = 30 * time.Second
	// adapterReadyTimeout is how long EnsureStarted waits for Serve to accept clients.
	adapterReadyTimeout = 15 * time.Second
	// markerBarrierTimeout is how long we wait for the sync barrier key to become readable.
	markerBarrierTimeout = 30 * time.Second
	// serveShutdownTimeout is how long Close waits for Serve to exit before Shutdown.
	serveShutdownTimeout = 10 * time.Second
)

// getConfig returns configuration values from environment variables with defaults
func getConfig() (etcdAdapterAddr, apisixKeyPrefix string) {
	etcdAdapterAddr = os.Getenv(envEtcdAdapterAddr)
	if etcdAdapterAddr == "" {
		etcdAdapterAddr = defaultEtcdAdapterAddr
	}
	apisixKeyPrefix = normalizeKeyPrefix(os.Getenv(envApisixKeyPrefix))
	return
}

// normalizeKeyPrefix canonicalizes the etcd namespace to leading slash, no
// trailing slash (except root) so keys never contain duplicate slashes.
func normalizeKeyPrefix(raw string) string {
	prefix := strings.TrimSpace(raw)
	if prefix == "" {
		prefix = defaultApisixKeyPrefix
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	prefix = strings.TrimRight(prefix, "/")
	if prefix == "" {
		return "/"
	}
	return prefix
}

func kineKey(prefix string, parts ...string) string {
	base := strings.TrimRight(prefix, "/")
	return base + "/" + strings.Join(parts, "/")
}

func syncBarrierKeyPath() string {
	_, prefix := getConfig()
	return kineKey(prefix, syncBarrierKey)
}

// dialEndpoint converts a listen address into a client dial target.
func dialEndpoint(listenAddr string) (string, error) {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return "", err
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

// Compile-time proof KindExecutor keeps satisfying the executor interfaces
// Client dispatches on; caught here rather than at first pingsix sync.
var (
	_ ADCExecutor         = (*KindExecutor)(nil)
	_ ClosableExecutor    = (*KindExecutor)(nil)
	_ LeaderAwareExecutor = (*KindExecutor)(nil)
)

// KindExecutor implements ADCExecutor interface using Kine to sync resources.
// The etcd adapter is started lazily via EnsureStarted (leader-only) so
// follower pods never expose an empty in-memory store.
type KindExecutor struct {
	log logr.Logger

	// syncMu serializes diff -> adapter push -> barrier -> cache apply across
	// concurrent callers (e.g. periodic sync and immediate delete sync).
	// Lock ordering: always acquire syncMu before mu; EnsureStarted/Close do not
	// take syncMu so shutdown can unblock an in-flight sync via serveDone.
	syncMu sync.Mutex

	mu        sync.Mutex
	cache     kine.Cache
	differ    kine.Differ
	adapter   adapter.Adapter
	listener  net.Listener
	cancel    context.CancelFunc
	serveDone chan struct{}
	endpoint  string
	// externalCfg is non-nil when PINGSIX_ETCD_ENDPOINTS selects an external
	// etcd store instead of the embedded in-process adapter.
	externalCfg   *externalEtcdConfig
	external      *externalEtcdWriter
	statusChecker *pingSIXStatusChecker

	running        atomic.Bool
	syncedOnce     atomic.Bool
	syncGeneration atomic.Int64
	markerCreated  atomic.Bool
}

// NewKindExecutor creates a new KindExecutor without starting the etcd adapter.
func NewKindExecutor(log logr.Logger) (*KindExecutor, error) {
	cache, err := kine.NewMemDBCache()
	if err != nil {
		return nil, fmt.Errorf("failed to create cache: %w", err)
	}

	externalCfg, err := loadExternalEtcdConfig()
	if err != nil {
		return nil, err
	}
	statusChecker, err := newPingSIXStatusCheckerFromEnv()
	if err != nil {
		return nil, err
	}
	return &KindExecutor{
		log:           log,
		cache:         cache,
		differ:        kine.NewDiffer(cache),
		externalCfg:   externalCfg,
		statusChecker: statusChecker,
	}, nil
}

// EnsureStarted starts the etcd adapter if it is not already running and waits
// until it accepts etcd clients (Serve finished initializing).
func (e *KindExecutor) EnsureStarted() error {
	e.mu.Lock()
	if e.running.Load() {
		e.mu.Unlock()
		return nil
	}
	if e.externalCfg != nil {
		e.mu.Unlock()
		writer, err := newExternalEtcdWriter(e.log, e.externalCfg)
		if err != nil {
			return err
		}
		e.mu.Lock()
		if e.running.Load() {
			e.mu.Unlock()
			_ = writer.Close()
			return nil
		}
		e.external = writer
		e.running.Store(true)
		e.mu.Unlock()
		e.log.Info("external pingsix etcd backend started", "endpoints", len(e.externalCfg.endpoints), "prefix", e.externalCfg.prefix)
		return nil
	}

	ada, ln, err := newEtcdAdapter()
	if err != nil {
		e.mu.Unlock()
		return err
	}

	endpoint, err := dialEndpoint(ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		e.mu.Unlock()
		return fmt.Errorf("failed to derive etcd dial endpoint: %w", err)
	}

	// New adapter backends start empty. Rebuild the in-memory cache/differ so
	// the next Diff emits a full snapshot instead of a marker-only update.
	cache, err := kine.NewMemDBCache()
	if err != nil {
		_ = ln.Close()
		e.mu.Unlock()
		return fmt.Errorf("failed to rebuild cache for new adapter: %w", err)
	}
	e.cache = cache
	e.differ = kine.NewDiffer(cache)
	e.markerCreated.Store(false)
	e.syncedOnce.Store(false)

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan struct{})
	e.adapter = ada
	e.listener = ln
	e.cancel = cancel
	e.serveDone = serveDone
	e.endpoint = endpoint
	listenAddr := ln.Addr().String()

	go func() {
		defer close(serveDone)
		if err := ada.Serve(ctx, ln); err != nil {
			e.log.Error(err, "etcd adapter serve error")
		}
		e.running.Store(false)
		e.syncedOnce.Store(false)
	}()
	e.mu.Unlock()

	// Wait for readiness without holding mu so Close can proceed if needed.
	readyCtx, readyCancel := context.WithTimeout(context.Background(), adapterReadyTimeout)
	defer readyCancel()
	if err := e.waitAdapterReady(readyCtx, endpoint); err != nil {
		_ = e.Close(context.Background())
		return fmt.Errorf("etcd adapter failed to become ready: %w", err)
	}

	e.mu.Lock()
	e.running.Store(true)
	e.mu.Unlock()
	e.log.Info("etcd adapter started", "addr", listenAddr, "endpoint", endpoint)
	return nil
}

func newEtcdAdapter() (adapter.Adapter, net.Listener, error) {
	a := adapter.NewEtcdAdapter(nil)

	etcdAdapterAddr, _ := getConfig()
	ln, err := net.Listen("tcp", etcdAdapterAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to listen on %s: %w", etcdAdapterAddr, err)
	}

	return a, ln, nil
}

func (e *KindExecutor) waitAdapterReady(ctx context.Context, endpoint string) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		cli, err := e.newEtcdClient(endpoint)
		if err == nil {
			cctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			_, getErr := cli.Get(cctx, "health-check")
			cancel()
			_ = cli.Close()
			if getErr == nil {
				return nil
			}
			lastErr = getErr
		} else {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				return fmt.Errorf("%w: last error: %v", ctx.Err(), lastErr)
			}
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (e *KindExecutor) newEtcdClient(endpoint string) (*clientv3.Client, error) {
	return clientv3.New(clientv3.Config{
		Endpoints:   []string{endpoint},
		DialTimeout: 500 * time.Millisecond,
	})
}

// Close gracefully shuts down the etcd adapter and clears synced state.
// It waits for Serve to exit before calling Shutdown to avoid data races on
// the adapter's internal gRPC server fields.
func (e *KindExecutor) Close(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.syncedOnce.Store(false)
	e.running.Store(false)
	e.markerCreated.Store(false)

	if e.external != nil {
		external := e.external
		e.external = nil
		if err := external.Close(); err != nil {
			e.log.Error(err, "failed to close external etcd client")
		}
	}

	if e.cancel != nil {
		e.cancel()
		e.cancel = nil
	}
	if e.listener != nil {
		_ = e.listener.Close()
		e.listener = nil
	}

	if e.serveDone != nil {
		select {
		case <-e.serveDone:
		case <-time.After(serveShutdownTimeout):
			e.log.Info("timed out waiting for etcd adapter Serve to exit")
		case <-ctx.Done():
		}
		e.serveDone = nil
	}

	if e.adapter != nil {
		ada := e.adapter
		e.adapter = nil
		// Serve has exited (or timed out); Shutdown is best-effort cleanup.
		func() {
			defer func() {
				if r := recover(); r != nil {
					e.log.Info("etcd adapter shutdown recovered from panic", "panic", r)
				}
			}()
			if err := ada.Shutdown(ctx); err != nil {
				e.log.V(1).Info("etcd adapter shutdown returned error", "error", err)
			}
		}()
	}
	e.endpoint = ""
	e.log.Info("etcd adapter stopped")
	return nil
}

// UsesExternalEtcd reports whether this executor writes to an external etcd
// instead of serving the embedded in-process adapter endpoint.
func (e *KindExecutor) UsesExternalEtcd() bool {
	return e.externalCfg != nil
}

// MarkSynced records that at least one successful sync completed.
func (e *KindExecutor) MarkSynced() {
	e.syncedOnce.Store(true)
}

// Healthy returns true only when the backend is running and has synced once.
// The external-etcd backend additionally probes reachability (cached), since
// its etcd can die independently of this process while the in-process flags
// would keep reporting healthy forever.
func (e *KindExecutor) Healthy() bool {
	if e.externalCfg != nil {
		e.mu.Lock()
		ext := e.external
		e.mu.Unlock()
		return e.running.Load() && e.syncedOnce.Load() && ext != nil && ext.healthy()
	}
	return e.running.Load() && e.syncedOnce.Load()
}

// ExecuteDirect executes sync directly with in-memory resources, bypassing file I/O.
func (e *KindExecutor) ExecuteDirect(ctx context.Context, resources *adctypes.Resources, labels map[string]string, adcTypes []string) error {
	if err := e.EnsureStarted(); err != nil {
		return err
	}
	return e.runKindSync(ctx, resources, labels, adcTypes)
}

// Execute implements the ADCExecutor interface for the pingsix (kine) backend:
// resources are already in memory, so syncing transfers them directly to the
// embedded etcd adapter instead of making an ADC HTTP round trip. The status
// follows the HTTP executor's convention (200 on success, 0 when the call
// never got a response) so Client.Sync's error metric stays meaningful.
func (e *KindExecutor) Execute(ctx context.Context, _ adctypes.Config, resources *adctypes.Resources, labels map[string]string, adcTypes []string) (int, error) {
	if err := e.ExecuteDirect(ctx, resources, labels, adcTypes); err != nil {
		return 0, err
	}
	return http.StatusOK, nil
}

// Validate implements the ADCExecutor interface. In pingsix (kine) mode there
// is no separate ADC validation server to dry-run against, so validation
// transfers the resources to their kine form purely in memory without writing
// to etcd: anything the transfer rejects would fail the real sync too.
// It intentionally does NOT call EnsureStarted, because the admission webhook
// owns its own Client/KindExecutor; starting an adapter here would collide on
// ETCD_ADAPTER_ADDR on the leader pod or start an empty adapter on followers.
func (e *KindExecutor) Validate(_ context.Context, config adctypes.Config, resources *adctypes.Resources, _ map[string]string, _ []string) error {
	if resources == nil {
		return nil
	}
	if verr := kine.ValidateResourcesForPingSIX(resources); verr != nil {
		return validationError(config.Name, verr)
	}
	if _, err := kine.TransferResources(resources); err != nil {
		return transferValidationError(config.Name, err)
	}
	return nil
}

func validationError(name string, verr *kine.PingSIXValidationError) types.ADCValidationError {
	details := make([]types.ADCValidationDetail, 0, len(verr.Issues))
	for _, issue := range verr.Issues {
		pkgmetrics.RecordPingSIXValidationError(issue.ResourceType)
		details = append(details, types.ADCValidationDetail{
			ResourceType: issue.ResourceType,
			ResourceName: firstNonEmpty(issue.ResourceName, issue.ResourceID),
			Message:      issue.Message,
		})
	}
	return types.ADCValidationError{
		Name: name,
		FailedErrors: []types.ADCValidationServerAddrError{{
			ServerAddr:       "pingsix",
			Err:              verr.Error(),
			ValidationErrors: details,
		}},
	}
}

func transferValidationError(name string, err error) types.ADCValidationError {
	return types.ADCValidationError{
		Name: name,
		FailedErrors: []types.ADCValidationServerAddrError{{
			ServerAddr: "pingsix",
			Err:        err.Error(),
			ValidationErrors: []types.ADCValidationDetail{{
				Message: err.Error(),
			}},
		}},
	}
}

func executionValidationError(verr *kine.PingSIXValidationError) types.ADCExecutionServerAddrError {
	failed := make([]adctypes.SyncStatus, 0, len(verr.Issues))
	for _, issue := range verr.Issues {
		pkgmetrics.RecordPingSIXValidationError(issue.ResourceType)
		failed = append(failed, adctypes.SyncStatus{
			Event: adctypes.StatusEvent{
				ResourceType: issue.ResourceType,
				ResourceID:   issue.ResourceID,
				ResourceName: firstNonEmpty(issue.ResourceName, issue.ResourceID),
			},
			Reason: issue.Message,
		})
	}
	return types.ADCExecutionServerAddrError{
		ServerAddr:     "pingsix",
		Err:            verr.Error(),
		FailedStatuses: failed,
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (e *KindExecutor) runKindSync(ctx context.Context, resources *adctypes.Resources, labels map[string]string, adcTypes []string) error {
	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	e.mu.Lock()
	ada := e.adapter
	endpoint := e.endpoint
	differ := e.differ
	cache := e.cache
	serveDone := e.serveDone
	e.mu.Unlock()
	if ada == nil && e.externalCfg == nil {
		return errors.New("etcd adapter is not started")
	}

	if verr := kine.ValidateResourcesForPingSIX(resources); verr != nil {
		return executionValidationError(verr)
	}

	backendLabel := "embedded-adapter"
	if e.externalCfg != nil {
		backendLabel = "external-etcd"
	}

	e.log.V(1).Info("transferring ADC resources to Kine resources")
	transferredResources, err := kine.TransferResources(resources)
	if err != nil {
		pkgmetrics.RecordPingSIXSync(backendLabel, "failure")
		pkgmetrics.RecordPingSIXSyncFailure("transfer")
		return types.ADCExecutionServerAddrError{
			ServerAddr: "pingsix",
			Err:        fmt.Sprintf("failed to transfer resources: %v", err),
		}
	}
	if e.externalCfg != nil {
		e.mu.Lock()
		ext := e.external
		e.mu.Unlock()
		if ext == nil {
			return errors.New("external pingsix etcd backend is not started")
		}
		revision, err := ext.sync(ctx, transferredResources)
		if err != nil {
			pkgmetrics.RecordPingSIXSync("external-etcd", "failure")
			pkgmetrics.RecordPingSIXSyncFailure("external-etcd")
			return types.ADCExecutionServerAddrError{
				ServerAddr: "pingsix",
				Err:        fmt.Sprintf("external etcd sync failed: %v", err),
			}
		}
		if err := e.waitForPingSIXPublished(ctx, revision); err != nil {
			pkgmetrics.RecordPingSIXSync("external-etcd", "failure")
			pkgmetrics.RecordPingSIXSyncFailure("publish-confirmation")
			return types.ADCExecutionServerAddrError{
				ServerAddr: "pingsix",
				Err:        err.Error(),
			}
		}
		pkgmetrics.RecordPingSIXSync("external-etcd", "success")
		return nil
	}

	kineTypes := e.convertADCTypesToKineTypes(adcTypes)

	e.log.V(1).Info("generating diff events")
	diffOpts := &kine.DiffOptions{
		Labels: labels,
		Types:  kineTypes,
	}
	events, err := differ.Diff(transferredResources, diffOpts)
	if err != nil {
		pkgmetrics.RecordPingSIXSync(backendLabel, "failure")
		pkgmetrics.RecordPingSIXSyncFailure("diff")
		return fmt.Errorf("failed to diff resources: %w", err)
	}

	e.log.Info("diff completed", "totalEvents", len(events))

	// Build adapter events without mutating local cache first. Cache is applied
	// only after the internal sync barrier key is confirmed readable.
	adapterEvents := make([]*adapter.Event, 0, len(events)+1)
	for _, event := range events {
		adapterEvent, err := e.convertToAdapterEvent(event)
		if err != nil {
			e.log.Error(err, "failed to convert event", "event", event)
			return fmt.Errorf("failed to convert event: %w", err)
		}
		adapterEvents = append(adapterEvents, adapterEvent)
	}

	markerEvent, generation, err := e.buildSyncMarkerEvent()
	if err != nil {
		return err
	}
	adapterEvents = append(adapterEvents, markerEvent)

	e.log.V(1).Info("sending events to etcd adapter", "count", len(adapterEvents), "generation", generation)
	select {
	case ada.EventCh() <- adapterEvents:
		e.log.Info("successfully sent events to etcd adapter")
	case <-serveDone:
		return errors.New("etcd adapter stopped while sending events")
	case <-time.After(adapterEventTimeout):
		return fmt.Errorf("timeout sending events to etcd adapter after %s", adapterEventTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}

	barrierRevision, err := e.waitForSyncBarrier(ctx, serveDone, endpoint, generation)
	if err != nil {
		pkgmetrics.RecordPingSIXSync(backendLabel, "failure")
		pkgmetrics.RecordPingSIXSyncFailure("barrier")
		return fmt.Errorf("sync barrier failed: %w", err)
	}
	if err := e.verifyAppliedEvents(ctx, endpoint, events); err != nil {
		pkgmetrics.RecordPingSIXSync(backendLabel, "failure")
		pkgmetrics.RecordPingSIXSyncFailure("verification")
		return fmt.Errorf("pingsix etcd adapter state verification failed: %w", err)
	}

	for _, event := range events {
		if err := applyCacheChange(cache, event); err != nil {
			pkgmetrics.RecordPingSIXSync(backendLabel, "failure")
			pkgmetrics.RecordPingSIXSyncFailure("cache-apply")
			e.log.Error(err, "failed to apply cache change after barrier", "event", event)
			return fmt.Errorf("failed to apply cache change: %w", err)
		}
	}
	if err := e.waitForPingSIXPublished(ctx, barrierRevision); err != nil {
		pkgmetrics.RecordPingSIXSync("embedded-adapter", "failure")
		pkgmetrics.RecordPingSIXSyncFailure("publish-confirmation")
		return types.ADCExecutionServerAddrError{ServerAddr: "pingsix", Err: err.Error()}
	}
	pkgmetrics.RecordPingSIXSync("embedded-adapter", "success")
	return nil
}

// PublishSyncMarker writes only the internal sync barrier key and waits until
// it is readable. Used when a sync produces no resource events (empty graph)
// so EnsureStarted backends still get a consume barrier before MarkSynced.
// Consumers (PingSIX) must not depend on this key; use etcd-serving instead.
func (e *KindExecutor) PublishSyncMarker(ctx context.Context) error {
	if err := e.EnsureStarted(); err != nil {
		return err
	}
	if e.externalCfg != nil {
		// External etcd syncs commit the full graph per round directly to
		// etcd (in bounded-size transactions); there is no in-process adapter
		// consumption barrier to wait for.
		return nil
	}

	e.syncMu.Lock()
	defer e.syncMu.Unlock()

	e.mu.Lock()
	ada := e.adapter
	endpoint := e.endpoint
	serveDone := e.serveDone
	e.mu.Unlock()
	if ada == nil {
		return errors.New("etcd adapter is not started")
	}

	markerEvent, generation, err := e.buildSyncMarkerEvent()
	if err != nil {
		return err
	}

	select {
	case ada.EventCh() <- []*adapter.Event{markerEvent}:
		e.log.V(1).Info("published sync barrier key", "generation", generation)
	case <-serveDone:
		return errors.New("etcd adapter stopped while publishing sync barrier")
	case <-time.After(adapterEventTimeout):
		return fmt.Errorf("timeout publishing sync barrier after %s", adapterEventTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}

	if _, err := e.waitForSyncBarrier(ctx, serveDone, endpoint, generation); err != nil {
		return fmt.Errorf("sync barrier failed: %w", err)
	}
	return nil
}

func (e *KindExecutor) buildSyncMarkerEvent() (*adapter.Event, int64, error) {
	gen := e.syncGeneration.Add(1)
	value, err := json.Marshal(map[string]any{
		"generation": gen,
		"timestamp":  time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to marshal sync barrier: %w", err)
	}
	evType := adapter.EventUpdate
	if e.markerCreated.CompareAndSwap(false, true) {
		evType = adapter.EventAdd
	}
	return &adapter.Event{
		Key:   syncBarrierKeyPath(),
		Type:  evType,
		Value: value,
	}, gen, nil
}

type syncBarrierValue struct {
	Generation int64 `json:"generation"`
}

func (e *KindExecutor) waitForSyncBarrier(ctx context.Context, serveDone <-chan struct{}, endpoint string, generation int64) (int64, error) {
	barrierCtx, cancel := context.WithTimeout(ctx, markerBarrierTimeout)
	defer cancel()

	cli, err := e.newEtcdClient(endpoint)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err := cli.Close(); err != nil {
			e.log.Error(err, "failed to close etcd client")
		}
	}()

	key := syncBarrierKeyPath()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		gctx, gcancel := context.WithTimeout(barrierCtx, 500*time.Millisecond)
		resp, err := cli.Get(gctx, key)
		gcancel()
		if err == nil && len(resp.Kvs) > 0 {
			var marker syncBarrierValue
			if jsonErr := json.Unmarshal(resp.Kvs[0].Value, &marker); jsonErr == nil {
				if marker.Generation >= generation {
					e.log.V(1).Info("sync barrier passed", "generation", generation)
					var revision int64
					if resp.Header != nil {
						revision = resp.Header.Revision
					}
					return revision, nil
				}
			}
		}

		select {
		case <-serveDone:
			return 0, errors.New("etcd adapter stopped while waiting for sync barrier")
		case <-barrierCtx.Done():
			return 0, fmt.Errorf("timed out waiting for sync barrier generation %d: %w", generation, barrierCtx.Err())
		case <-ticker.C:
		}
	}
}

func (e *KindExecutor) waitForPingSIXPublished(ctx context.Context, revision int64) error {
	if e.statusChecker == nil {
		return nil
	}
	return e.statusChecker.waitObserved(ctx, revision)
}

func (e *KindExecutor) verifyAppliedEvents(ctx context.Context, endpoint string, events []kine.Event) error {
	if len(events) == 0 {
		return nil
	}
	cli, err := e.newEtcdClient(endpoint)
	if err != nil {
		return err
	}
	defer func() { _ = cli.Close() }()

	_, prefix := getConfig()
	verifyCtx, cancel := context.WithTimeout(ctx, markerBarrierTimeout)
	defer cancel()

	check := func(event kine.Event, got []byte, present bool) error {
		key := kineKey(prefix, string(event.ResourceType), event.ResourceID)
		switch event.Type {
		case kine.EventTypeCreate, kine.EventTypeUpdate:
			expected, err := json.Marshal(event.NewValue)
			if err != nil {
				return fmt.Errorf("marshal expected value for %s: %w", key, err)
			}
			if !present {
				return fmt.Errorf("key %s missing after sync", key)
			}
			if !bytes.Equal(got, expected) {
				return fmt.Errorf("key %s value differs after sync", key)
			}
		case kine.EventTypeDelete:
			if present {
				return fmt.Errorf("key %s still present after delete", key)
			}
		}
		return nil
	}

	// Small batches read back only the touched keys; large batches (initial
	// sync of a big graph) use one prefix scan instead of thousands of reads.
	// The prefix scan is O(graph size), which is why it is not the default.
	const perKeyVerifyThreshold = 64
	if len(events) <= perKeyVerifyThreshold {
		for _, event := range events {
			key := kineKey(prefix, string(event.ResourceType), event.ResourceID)
			resp, err := cli.Get(verifyCtx, key)
			if err != nil {
				return fmt.Errorf("read back etcd adapter state for %s: %w", key, err)
			}
			var got []byte
			present := len(resp.Kvs) > 0
			if present {
				got = resp.Kvs[0].Value
			}
			if err := check(event, got, present); err != nil {
				return err
			}
		}
		return nil
	}

	resp, err := cli.Get(verifyCtx, kineKey(prefix, ""), clientv3.WithPrefix())
	if err != nil {
		return fmt.Errorf("read back etcd adapter state: %w", err)
	}
	actual := make(map[string][]byte, len(resp.Kvs))
	for _, kv := range resp.Kvs {
		actual[string(kv.Key)] = kv.Value
	}
	for _, event := range events {
		key := kineKey(prefix, string(event.ResourceType), event.ResourceID)
		got, present := actual[key]
		if err := check(event, got, present); err != nil {
			return err
		}
	}
	return nil
}

// convertADCTypesToKineTypes converts ADC resource types to Kine resource types
// ADC Service -> Kine Service + Route
// ADC SSL -> Kine SSL
// ADC GlobalRule -> Kine GlobalRule
func (e *KindExecutor) convertADCTypesToKineTypes(adcTypes []string) []string {
	if len(adcTypes) == 0 {
		return nil
	}

	kineTypesSet := make(map[string]bool)
	for _, adcType := range adcTypes {
		switch adcType {
		case adctypes.TypeService:
			kineTypesSet[string(kine.ResourceTypeService)] = true
			kineTypesSet[string(kine.ResourceTypeRoute)] = true
			kineTypesSet[string(kine.ResourceTypeUpstream)] = true
		case adctypes.TypeSSL:
			kineTypesSet[string(kine.ResourceTypeSSL)] = true
		case adctypes.TypeGlobalRule:
			kineTypesSet[string(kine.ResourceTypeGlobalRule)] = true
		}
	}

	kineTypes := make([]string, 0, len(kineTypesSet))
	for kineType := range kineTypesSet {
		kineTypes = append(kineTypes, kineType)
	}

	e.log.V(1).Info("converted ADC types to Kine types", "adcTypes", adcTypes, "kineTypes", kineTypes)
	return kineTypes
}

func applyCacheChange(cache kine.Cache, event kine.Event) error {
	switch event.Type {
	case kine.EventTypeCreate, kine.EventTypeUpdate:
		return cache.Insert(event.NewValue)
	case kine.EventTypeDelete:
		return cache.Delete(event.OldValue)
	default:
		return fmt.Errorf("unknown event type: %s", event.Type)
	}
}

func (e *KindExecutor) convertToAdapterEvent(event kine.Event) (*adapter.Event, error) {
	_, apisixKeyPrefix := getConfig()
	key := kineKey(apisixKeyPrefix, string(event.ResourceType), event.ResourceID)

	adapterEvent := &adapter.Event{
		Key: key,
	}

	switch event.Type {
	case kine.EventTypeCreate, kine.EventTypeUpdate:
		// The adapter's update handler falls back to create when the key is
		// missing, which makes it an idempotent upsert. Using it for creates
		// too means a retried sync after a partial apply converges instead of
		// being silently ignored by the adapter's add handler.
		adapterEvent.Type = adapter.EventUpdate
	case kine.EventTypeDelete:
		adapterEvent.Type = adapter.EventDelete
	default:
		return nil, fmt.Errorf("unknown event type: %s", event.Type)
	}

	if event.Type != kine.EventTypeDelete {
		valueBytes, err := json.Marshal(event.NewValue)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal new value: %w", err)
		}
		adapterEvent.Value = valueBytes
	}

	return adapterEvent, nil
}
