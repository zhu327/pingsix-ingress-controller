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
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"

	adctypes "github.com/apache/apisix-ingress-controller/api/adc"
)

func TestKindExecutor_LazyStartAndHealthy(t *testing.T) {
	t.Setenv(envEtcdAdapterAddr, "127.0.0.1:0")

	e, err := NewKindExecutor(logr.Discard())
	require.NoError(t, err)
	require.False(t, e.Healthy(), "unstarted executor must not be healthy")

	require.NoError(t, e.EnsureStarted())
	require.False(t, e.Healthy(), "running but unsynced executor must not be healthy")

	e.MarkSynced()
	require.True(t, e.Healthy())

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, e.Close(ctx))
	require.False(t, e.Healthy(), "closed executor must not be healthy")
}

func TestKindExecutor_PublishSyncMarkerBarrier(t *testing.T) {
	t.Setenv(envEtcdAdapterAddr, "127.0.0.1:0")

	e, err := NewKindExecutor(logr.Discard())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	require.NoError(t, e.PublishSyncMarker(ctx))
	require.False(t, e.Healthy())
	e.MarkSynced()
	require.True(t, e.Healthy())

	require.NoError(t, e.Close(ctx))
}

func TestKindExecutor_ExecuteDirectWritesMarker(t *testing.T) {
	t.Setenv(envEtcdAdapterAddr, "127.0.0.1:0")

	e, err := NewKindExecutor(logr.Discard())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resources := &adctypes.Resources{}
	require.NoError(t, e.ExecuteDirect(ctx, resources, nil, nil))
	e.MarkSynced()
	require.True(t, e.Healthy())

	require.NoError(t, e.Close(ctx))
}

func TestKindExecutor_RebuildCacheOnAdapterRestart(t *testing.T) {
	t.Setenv(envEtcdAdapterAddr, "127.0.0.1:0")
	t.Setenv(envApisixKeyPrefix, "/apisix")

	e, err := NewKindExecutor(logr.Discard())
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	resources := sampleADCResources()
	require.NoError(t, e.ExecuteDirect(ctx, resources, nil, nil))
	e.MarkSynced()

	svcKey := "/apisix/services/svc-restart-1"
	require.NoError(t, assertEtcdKeyExists(ctx, e.endpoint, svcKey))

	// Simulate adapter abnormal exit / Close, then start a fresh empty backend.
	require.NoError(t, e.Close(ctx))
	require.NoError(t, e.EnsureStarted())

	// Re-sync identical resources. Without cache rebuild this would emit only a
	// barrier key and leave the new adapter empty of business config.
	require.NoError(t, e.ExecuteDirect(ctx, resources, nil, nil))
	e.MarkSynced()
	require.NoError(t, assertEtcdKeyExists(ctx, e.endpoint, svcKey))

	routeHash := sha1Hex("restart-svc.route1")
	require.NoError(t, assertEtcdKeyExists(ctx, e.endpoint, "/apisix/routes/"+routeHash))

	require.NoError(t, e.Close(ctx))
}

func sampleADCResources() *adctypes.Resources {
	priority := int64(10)
	return &adctypes.Resources{
		Services: []*adctypes.Service{
			{
				Metadata: adctypes.Metadata{
					ID:   "svc-restart-1",
					Name: "restart-svc",
				},
				Hosts: []string{"example.com"},
				Upstream: &adctypes.Upstream{
					Metadata: adctypes.Metadata{
						ID:   "upstream-1",
						Name: "restart-upstream",
					},
					Nodes: adctypes.UpstreamNodes{
						{Host: "127.0.0.1", Port: 8080, Weight: 100},
					},
					Type:   adctypes.Roundrobin,
					Scheme: "http",
				},
				Routes: []*adctypes.Route{
					{
						Metadata: adctypes.Metadata{
							Name: "route1",
						},
						Uris:     []string{"/api"},
						Methods:  []string{"GET"},
						Priority: &priority,
					},
				},
			},
		},
	}
}

func sha1Hex(input string) string {
	sum := sha1.Sum([]byte(input))
	return hex.EncodeToString(sum[:])
}

func assertEtcdKeyExists(ctx context.Context, endpoint, key string) error {
	cli, err := clientv3.New(clientv3.Config{
		Endpoints:   []string{endpoint},
		DialTimeout: time.Second,
	})
	if err != nil {
		return err
	}
	defer func() {
		_ = cli.Close()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		gctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		resp, err := cli.Get(gctx, key)
		cancel()
		if err == nil && len(resp.Kvs) > 0 {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("etcd key %q not found on %s", key, endpoint)
}
