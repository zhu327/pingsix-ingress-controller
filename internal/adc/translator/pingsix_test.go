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

package translator

import (
	"context"
	"math"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/apache/apisix-ingress-controller/api/v1alpha1"
	"github.com/apache/apisix-ingress-controller/internal/provider"
)

func TestCompressPingSIXPriority(t *testing.T) {
	// Gateway API bitfield uses up to bit 38; pingsix only accepts u32.
	priority := uint64(63)<<31 | uint64(32)<<23 | 1<<22 | 2<<17 | 3<<12 | 16<<7
	got := compressPingSIXPriority(priority)
	assert.LessOrEqual(t, got, uint64(math.MaxUint32))
	assert.Equal(t, priority>>7, got)

	// The shift is unconditional so the mapping stays monotonic across the
	// u32 threshold: a short exact hostname (precise-length bits set, raw
	// value above u32) must keep outranking a long wildcard hostname (raw
	// value below u32). Compressing only above-threshold values inverted
	// exactly this pair.
	exact := uint64(4)<<31 | uint64(4)<<23 | 16<<7 // host "x.io"
	wildcard := uint64(30)<<23 | 16<<7             // host "*.reallylongwildcard.example" (len 30)
	require.Greater(t, exact, wildcard)
	assert.Greater(t, compressPingSIXPriority(exact), compressPingSIXPriority(wildcard))

	// Even the maximum HTTPRoute and GRPCRoute bitfields pack into u32.
	maxHTTP := uint64(255)<<31 | uint64(255)<<23 | 1<<22 | 31<<17 | 31<<12 | 16<<7
	assert.LessOrEqual(t, compressPingSIXPriority(maxHTTP), uint64(math.MaxUint32))
	maxGRPC := uint64(255)<<31 | uint64(255)<<23 | 15<<19 | 15<<15 | 31<<10 | 16<<5
	assert.LessOrEqual(t, compressPingSIXPriority(maxGRPC), uint64(math.MaxUint32))
}

func TestNewTranslatorForProviderPingSIX(t *testing.T) {
	assert.True(t, NewTranslatorForProvider(logr.Discard(), "", "pingsix").PingSIX)
	assert.False(t, NewTranslatorForProvider(logr.Discard(), "", "apisix").PingSIX)
}

func TestTranslateGatewayProxyToConfigPingSIXNeedsNoToken(t *testing.T) {
	tr := NewTranslatorForProvider(logr.Discard(), "", "pingsix")
	tctx := provider.NewDefaultTranslateContext(context.Background())
	gp := &v1alpha1.GatewayProxy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "gp"},
		Spec: v1alpha1.GatewayProxySpec{
			Provider: &v1alpha1.GatewayProxyProvider{
				Type: v1alpha1.ProviderTypeControlPlane,
				ControlPlane: &v1alpha1.ControlPlaneProvider{
					Mode: "pingsix",
				},
			},
		},
	}
	cfg, err := tr.TranslateGatewayProxyToConfigForProvider(tctx, gp, false, "pingsix")
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "pingsix", cfg.BackendType)

	// Mode is also defaulted when left empty on the GatewayProxy.
	gp.Spec.Provider.ControlPlane.Mode = ""
	cfg, err = tr.TranslateGatewayProxyToConfigForProvider(tctx, gp, false, "pingsix")
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "pingsix", cfg.BackendType)

	// A non-pingsix mode under the pingsix provider is a misconfiguration.
	gp.Spec.Provider.ControlPlane.Mode = "apisix"
	gp.Spec.Provider.ControlPlane.Auth = v1alpha1.ControlPlaneAuth{
		Type:     v1alpha1.AuthTypeAdminKey,
		AdminKey: &v1alpha1.AdminKeyAuth{Value: "token"},
	}
	_, err = tr.TranslateGatewayProxyToConfigForProvider(tctx, gp, false, "pingsix")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not supported by the pingsix provider")

	// Symmetric case: a pingsix-mode GatewayProxy under an APISIX provider
	// must be rejected here instead of producing a BackendType the HTTP ADC
	// executor cannot handle.
	gp.Spec.Provider.ControlPlane.Mode = "pingsix"
	_, err = tr.TranslateGatewayProxyToConfigForProvider(tctx, gp, false, "apisix")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not supported by the apisix provider")
	_ = ptr.To(true)
}
