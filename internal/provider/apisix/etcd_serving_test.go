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
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	adctypes "github.com/apache/apisix-ingress-controller/api/adc"
	"github.com/apache/apisix-ingress-controller/internal/adc/cache"
	adcclient "github.com/apache/apisix-ingress-controller/internal/adc/client"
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
