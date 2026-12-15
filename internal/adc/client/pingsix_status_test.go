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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPingSIXStatusCheckerWaitsForObservedRevision(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status/config" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("x-api-key") != "secret" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		observed := int64(5)
		if calls.Add(1) >= 2 {
			observed = 11
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"observed_revision": observed,
			"connected":         true,
			"ready":             true,
		})
	}))
	defer server.Close()
	t.Setenv(envPingSIXStatusURLs, server.URL)
	t.Setenv(envPingSIXStatusAPIKey, "secret")
	t.Setenv(envPingSIXStatusTime, "2s")

	checker, err := newPingSIXStatusCheckerFromEnv()
	if err != nil {
		t.Fatalf("new checker: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := checker.waitObserved(ctx, 10); err != nil {
		t.Fatalf("waitObserved: %v", err)
	}
	if calls.Load() < 2 {
		t.Fatalf("expected polling, got %d calls", calls.Load())
	}
}

func TestPingSIXStatusCheckerReportsCandidateRejected(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"observed_revision": 12,
			"error_kind":        "candidate_invalid",
			"last_error":        "candidate rejected during runtime preparation",
		})
	}))
	defer server.Close()
	t.Setenv(envPingSIXStatusURLs, server.URL+"/status/config")
	checker, err := newPingSIXStatusCheckerFromEnv()
	if err != nil {
		t.Fatalf("new checker: %v", err)
	}
	if err := checker.waitObserved(context.Background(), 10); err == nil {
		t.Fatal("expected candidate_invalid error")
	}
}

func TestPingSIXStatusCheckerTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"observed_revision": 1, "connected": true})
	}))
	defer server.Close()
	t.Setenv(envPingSIXStatusURLs, server.URL)
	t.Setenv(envPingSIXStatusTime, "150ms")
	checker, err := newPingSIXStatusCheckerFromEnv()
	if err != nil {
		t.Fatalf("new checker: %v", err)
	}
	if err := checker.waitObserved(context.Background(), 10); err == nil {
		t.Fatal("expected timeout waiting for observed revision")
	}
}

func TestPingSIXStatusCheckerReportsNonCandidateErrorKind(t *testing.T) {
	// Any error_kind at an already-observed revision is a rejection of this
	// revision, not just candidate_invalid, and must fail fast with the
	// data plane's own error text.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"observed_revision": 12,
			"error_kind":        "watch_error",
			"last_error":        "etcd watch lost",
		})
	}))
	defer server.Close()
	t.Setenv(envPingSIXStatusURLs, server.URL)
	t.Setenv(envPingSIXStatusTime, "5s")
	checker, err := newPingSIXStatusCheckerFromEnv()
	if err != nil {
		t.Fatalf("new checker: %v", err)
	}
	err = checker.waitObserved(context.Background(), 10)
	if err == nil {
		t.Fatal("expected error for non-candidate error_kind at observed revision")
	}
	if !strings.Contains(err.Error(), "etcd watch lost") {
		t.Fatalf("error %q does not carry the data plane's last_error", err)
	}
}

func TestPingSIXStatusCheckerTimeoutIncludesLastError(t *testing.T) {
	// While the data plane is still behind, its reported error must survive
	// into the timeout message instead of being replaced by a bare
	// "observed < required".
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"observed_revision": 3,
			"error_kind":        "candidate_invalid",
			"last_error":        "schema validation failed",
		})
	}))
	defer server.Close()
	t.Setenv(envPingSIXStatusURLs, server.URL)
	t.Setenv(envPingSIXStatusTime, "200ms")
	checker, err := newPingSIXStatusCheckerFromEnv()
	if err != nil {
		t.Fatalf("new checker: %v", err)
	}
	err = checker.waitObserved(context.Background(), 10)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "schema validation failed") || !strings.Contains(err.Error(), "candidate_invalid") {
		t.Fatalf("timeout error %q missing data-plane diagnostics", err)
	}
}
