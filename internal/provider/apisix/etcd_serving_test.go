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
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	adctypes "github.com/apache/apisix-ingress-controller/api/adc"
	"github.com/apache/apisix-ingress-controller/internal/adc/cache"
	adcclient "github.com/apache/apisix-ingress-controller/internal/adc/client"
	"github.com/apache/apisix-ingress-controller/internal/controller/label"
	"github.com/apache/apisix-ingress-controller/internal/controller/status"
	"github.com/apache/apisix-ingress-controller/internal/provider"
	"github.com/apache/apisix-ingress-controller/internal/provider/common"
	internaltypes "github.com/apache/apisix-ingress-controller/internal/types"
)

func newEtcdServingTestProvider(t *testing.T, kube client.Client) *apisixProvider {
	t.Helper()
	t.Setenv("POD_NAME", "controller-0")
	t.Setenv("POD_NAMESPACE", "ingress")
	return &apisixProvider{
		Options:   provider.Options{K8sClient: kube},
		log:       logr.Discard(),
		healthyFn: func() bool { return true },
	}
}

func seedPod(labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "controller-0",
			Namespace: "ingress",
			Labels:    labels,
		},
	}
}

func TestPromoteEtcdServing_RetriesAfterPatchFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	pod := seedPod(nil)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()

	var patches int
	kube := interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			if patches == 1 {
				return errors.New("conflict")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	d := newEtcdServingTestProvider(t, kube)

	d.promoteEtcdServing(context.Background())
	require.False(t, d.etcdServingLabeled, "failed promote must not set local flag")
	require.Equal(t, 1, patches)

	d.promoteEtcdServing(context.Background())
	require.True(t, d.etcdServingLabeled)
	require.Equal(t, 2, patches)

	got := &corev1.Pod{}
	require.NoError(t, kube.Get(context.Background(), client.ObjectKeyFromObject(pod), got))
	require.Equal(t, EtcdServingLabelValue, got.Labels[EtcdServingLabelKey])
}

func TestPromoteEtcdServing_AlreadyLabeled(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	pod := seedPod(map[string]string{EtcdServingLabelKey: EtcdServingLabelValue})
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()

	d := newEtcdServingTestProvider(t, kube)

	d.promoteEtcdServing(context.Background())
	require.True(t, d.etcdServingLabeled)
}

func TestDemoteEtcdServing_RetriesAfterPatchFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	pod := seedPod(map[string]string{EtcdServingLabelKey: EtcdServingLabelValue})
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()

	var patches int
	kube := interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			if patches == 1 {
				return errors.New("conflict")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	d := newEtcdServingTestProvider(t, kube)
	d.etcdServingLabeled = true

	d.demoteEtcdServing(context.Background())
	require.True(t, d.etcdServingLabeled, "failed demote must keep local flag for retry")
	require.Equal(t, 1, patches)

	d.demoteEtcdServing(context.Background())
	require.False(t, d.etcdServingLabeled)
	require.Equal(t, 2, patches)

	got := &corev1.Pod{}
	require.NoError(t, kube.Get(context.Background(), client.ObjectKeyFromObject(pod), got))
	_, has := got.Labels[EtcdServingLabelKey]
	require.False(t, has)
}

// TestSyncEmptyRoundMarksPingSIXSynced covers the ported finish-of-round
// contract: an empty sync round (no GatewayProxy configs, so no per-config
// push ran) must still publish the barrier and mark the pingsix executor
// synced, after which the etcd-serving label can be promoted.
func TestSyncEmptyRoundMarksPingSIXSynced(t *testing.T) {
	t.Setenv("ETCD_ADAPTER_ADDR", "127.0.0.1:0")
	t.Setenv("POD_NAME", "controller-0")
	t.Setenv("POD_NAMESPACE", "ingress")

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	pod := seedPod(nil)
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()

	cli, err := adcclient.New(logr.Discard(), "pingsix", time.Second)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	defer func() { _ = cli.Close(ctx) }()

	d := &apisixProvider{
		client:           cli,
		store:            cache.NewStore(logr.Discard()),
		configManager:    common.NewConfigManager[internaltypes.NamespacedNameKind, adctypes.Config](),
		syncLocks:        newKeyedMutex(),
		standaloneSyncer: adcclient.NewStandaloneSyncer(cli, logr.Discard()),
		Options:          provider.Options{K8sClient: kube},
		syncCh:           make(chan struct{}, 1),
		log:              logr.Discard(),
	}

	require.False(t, d.Healthy(), "provider must not be healthy before any sync round")
	require.NoError(t, d.sync(ctx))
	require.True(t, d.Healthy(), "a successful empty round must mark the executor synced")

	d.promoteEtcdServing(ctx)
	require.True(t, d.etcdServingLabeled)

	got := &corev1.Pod{}
	require.NoError(t, kube.Get(context.Background(), client.ObjectKeyFromObject(pod), got))
	require.Equal(t, EtcdServingLabelValue, got.Labels[EtcdServingLabelKey])
}

type noopStatusUpdater struct{}

func (noopStatusUpdater) Update(status.Update) {}

func reserveLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

// TestPingSIXProviderSyncUpdateAndDelete guards the full pingsix sync lifecycle
// through apisixProvider.pushConfig: creating resources writes them to etcd,
// re-syncing without changes does not emit an extra barrier write, and deleting
// the resource removes its keys from etcd (regression test for managed-by label
// scoping breaking kine.Differ.Diff).
func TestPingSIXProviderSyncUpdateAndDelete(t *testing.T) {
	addr := reserveLocalAddr(t)
	t.Setenv("ETCD_ADAPTER_ADDR", addr)
	t.Setenv("APISIX_KEY_PREFIX", "/apisix")

	cli, err := adcclient.New(logr.Discard(), adcclient.BackendPingSIX, time.Second)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	defer func() { _ = cli.Close(ctx) }()

	d := &apisixProvider{
		client:           cli,
		store:            cache.NewStore(logr.Discard()),
		configManager:    common.NewConfigManager[internaltypes.NamespacedNameKind, adctypes.Config](),
		syncLocks:        newKeyedMutex(),
		standaloneSyncer: adcclient.NewStandaloneSyncer(cli, logr.Discard()),
		updater:          noopStatusUpdater{},
		Options:          provider.Options{DefaultBackendMode: adcclient.BackendPingSIX},
		syncCh:           make(chan struct{}, 1),
		log:              logr.Discard(),
	}

	proxy := internaltypes.NamespacedNameKind{Kind: internaltypes.KindGatewayProxy, Namespace: "default", Name: "gp"}
	gateway := internaltypes.NamespacedNameKind{Kind: internaltypes.KindGateway, Namespace: "default", Name: "gw"}
	route := internaltypes.NamespacedNameKind{Kind: internaltypes.KindHTTPRoute, Namespace: "default", Name: "r1"}
	cfg := adctypes.Config{Name: proxy.String()}
	configs := map[internaltypes.NamespacedNameKind]adctypes.Config{proxy: cfg}

	routeLabels := map[string]string{
		label.LabelKind:      route.Kind,
		label.LabelNamespace: route.Namespace,
		label.LabelName:      route.Name,
		label.LabelManagedBy: label.LabelManagedByValue,
	}
	gwLabels := map[string]string{
		label.LabelKind:      gateway.Kind,
		label.LabelNamespace: gateway.Namespace,
		label.LabelName:      gateway.Name,
		label.LabelManagedBy: label.LabelManagedByValue,
	}

	// Keep Gateway referencing the GatewayProxy so the config stays in configManager
	// when the HTTPRoute is deleted.
	require.NoError(t, d.applyResourceState(gateway, configs, []string{adctypes.TypeSSL}, &adctypes.Resources{}, gwLabels, pluginsFromGatewayProxy))

	resources := &adctypes.Resources{
		Services: []*adctypes.Service{
			{
				Metadata: adctypes.Metadata{
					ID:     "svc-pingsix-1",
					Name:   "pingsix-svc",
					Labels: routeLabels,
				},
				Hosts: []string{"example.com"},
				Upstream: &adctypes.Upstream{
					Metadata: adctypes.Metadata{ID: "up-pingsix-1", Name: "pingsix-up"},
					Nodes:    adctypes.UpstreamNodes{{Host: "127.0.0.1", Port: 8080, Weight: 100}},
					Type:     adctypes.Roundrobin,
					Scheme:   "http",
				},
				Routes: []*adctypes.Route{
					{
						Metadata: adctypes.Metadata{
							ID:     "route-pingsix-1",
							Name:   "pingsix-route",
							Labels: routeLabels,
						},
						Uris: []string{"/api"},
					},
				},
			},
		},
	}
	require.NoError(t, d.applyResourceState(route, configs, []string{adctypes.TypeService}, resources, routeLabels, pluginsNone))

	// First sync creates service and route, and publishes exactly one barrier.
	require.NoError(t, d.sync(ctx))
	require.True(t, d.Healthy())

	etcdCli, err := clientv3.New(clientv3.Config{Endpoints: []string{addr}, DialTimeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = etcdCli.Close() }()

	svcResp, err := etcdCli.Get(ctx, "/apisix/services/svc-pingsix-1")
	require.NoError(t, err)
	require.Len(t, svcResp.Kvs, 1, "service must exist in etcd after sync")

	routeResp, err := etcdCli.Get(ctx, "/apisix/routes/route-pingsix-1")
	require.NoError(t, err)
	require.Len(t, routeResp.Kvs, 1, "route must exist in etcd after sync")

	readBarrierGen := func() int64 {
		resp, getErr := etcdCli.Get(ctx, "/apisix/.ingress_sync_barrier")
		require.NoError(t, getErr)
		require.Len(t, resp.Kvs, 1)
		var v struct {
			Generation int64 `json:"generation"`
		}
		require.NoError(t, json.Unmarshal(resp.Kvs[0].Value, &v))
		return v.Generation
	}
	require.Equal(t, int64(1), readBarrierGen(), "non-empty sync round must not publish a redundant barrier")

	// Second sync with unchanged state advances generation by 1 only.
	require.NoError(t, d.sync(ctx))
	require.Equal(t, int64(2), readBarrierGen())

	// Delete the HTTPRoute and sync: both service and route must be removed from etcd.
	_, err = d.removeResourceState(route, []string{adctypes.TypeService}, routeLabels, pluginsNone, false)
	require.NoError(t, err)
	require.NoError(t, d.sync(ctx))

	svcResp, err = etcdCli.Get(ctx, "/apisix/services/svc-pingsix-1")
	require.NoError(t, err)
	require.Empty(t, svcResp.Kvs, "deleted service must be removed from etcd")

	routeResp, err = etcdCli.Get(ctx, "/apisix/routes/route-pingsix-1")
	require.NoError(t, err)
	require.Empty(t, routeResp.Kvs, "deleted route must be removed from etcd")
}

func TestPingSIXProviderMergesMultipleGatewayProxyConfigs(t *testing.T) {
	addr := reserveLocalAddr(t)
	t.Setenv("ETCD_ADAPTER_ADDR", addr)
	t.Setenv("APISIX_KEY_PREFIX", "/apisix")

	cli, err := adcclient.New(logr.Discard(), adcclient.BackendPingSIX, time.Second)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	defer func() { _ = cli.Close(ctx) }()

	d := &apisixProvider{
		client:           cli,
		store:            cache.NewStore(logr.Discard()),
		configManager:    common.NewConfigManager[internaltypes.NamespacedNameKind, adctypes.Config](),
		syncLocks:        newKeyedMutex(),
		standaloneSyncer: adcclient.NewStandaloneSyncer(cli, logr.Discard()),
		updater:          noopStatusUpdater{},
		Options:          provider.Options{DefaultBackendMode: adcclient.BackendPingSIX},
		syncCh:           make(chan struct{}, 1),
		log:              logr.Discard(),
	}

	makeConfig := func(name string) map[internaltypes.NamespacedNameKind]adctypes.Config {
		proxy := internaltypes.NamespacedNameKind{Kind: internaltypes.KindGatewayProxy, Namespace: "default", Name: name}
		return map[internaltypes.NamespacedNameKind]adctypes.Config{
			proxy: {Name: proxy.String(), BackendType: adcclient.BackendPingSIX},
		}
	}
	routeKey := func(name string) internaltypes.NamespacedNameKind {
		return internaltypes.NamespacedNameKind{Kind: internaltypes.KindHTTPRoute, Namespace: "default", Name: name}
	}
	labelsFor := func(rk internaltypes.NamespacedNameKind) map[string]string {
		return map[string]string{
			label.LabelKind:      rk.Kind,
			label.LabelNamespace: rk.Namespace,
			label.LabelName:      rk.Name,
		}
	}
	addService := func(configName, svcID, routeID, path string) internaltypes.NamespacedNameKind {
		rk := routeKey(configName + "-route")
		labels := labelsFor(rk)
		resources := &adctypes.Resources{Services: []*adctypes.Service{{
			Metadata: adctypes.Metadata{ID: svcID, Name: svcID, Labels: labels},
			Hosts:    []string{svcID + ".example.com"},
			Upstream: &adctypes.Upstream{
				Metadata: adctypes.Metadata{ID: "up-" + svcID, Name: "up-" + svcID},
				Nodes:    adctypes.UpstreamNodes{{Host: "127.0.0.1", Port: 8080, Weight: 1}},
				Type:     adctypes.Roundrobin,
				Scheme:   "http",
			},
			Routes: []*adctypes.Route{{
				Metadata: adctypes.Metadata{ID: routeID, Name: routeID, Labels: labels},
				Uris:     []string{path},
			}},
		}}}
		require.NoError(t, d.applyResourceState(rk, makeConfig(configName), []string{adctypes.TypeService}, resources, labels, pluginsNone))
		return rk
	}
	rk1 := addService("gp1", "svc-gp1", "route-gp1", "/one")
	addService("gp2", "svc-gp2", "route-gp2", "/two")

	require.NoError(t, d.sync(ctx))

	etcdCli, err := clientv3.New(clientv3.Config{Endpoints: []string{addr}, DialTimeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = etcdCli.Close() }()
	for _, key := range []string{"/apisix/services/svc-gp1", "/apisix/services/svc-gp2", "/apisix/routes/route-gp1", "/apisix/routes/route-gp2"} {
		resp, getErr := etcdCli.Get(ctx, key)
		require.NoError(t, getErr)
		require.Len(t, resp.Kvs, 1, "merged pingsix graph must contain %s", key)
	}

	// Removing one config's service must keep the other config's resources.
	_, err = d.removeResourceState(rk1, []string{adctypes.TypeService}, labelsFor(rk1), pluginsNone, false)
	require.NoError(t, err)
	require.NoError(t, d.sync(ctx))
	resp, err := etcdCli.Get(ctx, "/apisix/services/svc-gp2")
	require.NoError(t, err)
	require.Len(t, resp.Kvs, 1)
	resp, err = etcdCli.Get(ctx, "/apisix/services/svc-gp1")
	require.NoError(t, err)
	require.Empty(t, resp.Kvs)
}

func TestPingSIXProviderDeletingLastConfigClearsGraph(t *testing.T) {
	addr := reserveLocalAddr(t)
	t.Setenv("ETCD_ADAPTER_ADDR", addr)
	t.Setenv("APISIX_KEY_PREFIX", "/apisix")

	cli, err := adcclient.New(logr.Discard(), adcclient.BackendPingSIX, time.Second)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	defer func() { _ = cli.Close(ctx) }()

	d := &apisixProvider{
		client:           cli,
		store:            cache.NewStore(logr.Discard()),
		configManager:    common.NewConfigManager[internaltypes.NamespacedNameKind, adctypes.Config](),
		syncLocks:        newKeyedMutex(),
		standaloneSyncer: adcclient.NewStandaloneSyncer(cli, logr.Discard()),
		updater:          noopStatusUpdater{},
		Options:          provider.Options{DefaultBackendMode: adcclient.BackendPingSIX},
		syncCh:           make(chan struct{}, 1),
		log:              logr.Discard(),
	}

	proxy := internaltypes.NamespacedNameKind{Kind: internaltypes.KindGatewayProxy, Namespace: "default", Name: "gp1"}
	rk := internaltypes.NamespacedNameKind{Kind: internaltypes.KindHTTPRoute, Namespace: "default", Name: "gp1-route"}
	labels := map[string]string{
		label.LabelKind:      rk.Kind,
		label.LabelNamespace: rk.Namespace,
		label.LabelName:      rk.Name,
	}
	resources := &adctypes.Resources{Services: []*adctypes.Service{{
		Metadata: adctypes.Metadata{ID: "svc-gp1", Name: "svc-gp1", Labels: labels},
		Hosts:    []string{"svc-gp1.example.com"},
		Upstream: &adctypes.Upstream{
			Metadata: adctypes.Metadata{ID: "up-svc-gp1", Name: "up-svc-gp1"},
			Nodes:    adctypes.UpstreamNodes{{Host: "127.0.0.1", Port: 8080, Weight: 1}},
			Type:     adctypes.Roundrobin,
			Scheme:   "http",
		},
		Routes: []*adctypes.Route{{
			Metadata: adctypes.Metadata{ID: "route-gp1", Name: "route-gp1", Labels: labels},
			Uris:     []string{"/one"},
		}},
	}}}
	configs := map[internaltypes.NamespacedNameKind]adctypes.Config{
		proxy: {Name: proxy.String(), BackendType: adcclient.BackendPingSIX},
	}
	require.NoError(t, d.applyResourceState(rk, configs, []string{adctypes.TypeService}, resources, labels, pluginsNone))
	require.NoError(t, d.sync(ctx))

	etcdCli, err := clientv3.New(clientv3.Config{Endpoints: []string{addr}, DialTimeout: time.Second})
	require.NoError(t, err)
	defer func() { _ = etcdCli.Close() }()
	resp, err := etcdCli.Get(ctx, "/apisix/services/svc-gp1")
	require.NoError(t, err)
	require.Len(t, resp.Kvs, 1)

	// Deleting the last GatewayProxy (its config disappears from the manager)
	// must push the empty graph, not leave the old resources served forever.
	d.configManager.Delete(proxy)
	require.NoError(t, d.sync(ctx))
	resp, err = etcdCli.Get(ctx, "/apisix/services/svc-gp1")
	require.NoError(t, err)
	require.Empty(t, resp.Kvs, "graph must be cleared when the last config is deleted")
	resp, err = etcdCli.Get(ctx, "/apisix/routes/route-gp1")
	require.NoError(t, err)
	require.Empty(t, resp.Kvs)
}
