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
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/apache/apisix-ingress-controller/internal/adc/kine"
)

const (
	envExternalEtcdEndpoints  = "PINGSIX_ETCD_ENDPOINTS"
	envExternalEtcdUser       = "PINGSIX_ETCD_USER"
	envExternalEtcdPassword   = "PINGSIX_ETCD_PASSWORD"
	envExternalEtcdCACert     = "PINGSIX_ETCD_TLS_CA_CERT"
	envExternalEtcdClientCert = "PINGSIX_ETCD_TLS_CLIENT_CERT"
	envExternalEtcdClientKey  = "PINGSIX_ETCD_TLS_CLIENT_KEY"

	externalEtcdGuardKey       = ".pingsix_graph_revision"
	externalEtcdGuardValue     = "pingsix-graph-v1"
	externalEtcdLegacyGuard    = "1"
	externalEtcdMaxTxnOps      = 100
	externalEtcdDialTimeout    = 5 * time.Second
	externalEtcdRequestTimeout = 30 * time.Second
	externalEtcdRetries        = 5
)

var externalEtcdResourceKinds = map[string]bool{
	"routes":       true,
	"services":     true,
	"upstreams":    true,
	"ssls":         true,
	"global_rules": true,
}

type externalEtcdConfig struct {
	endpoints []string
	user      string
	password  string
	tlsConfig *tls.Config
	prefix    string
}

func loadExternalEtcdConfig() (*externalEtcdConfig, error) {
	rawEndpoints := strings.TrimSpace(os.Getenv(envExternalEtcdEndpoints))
	if rawEndpoints == "" {
		return nil, nil
	}
	endpoints := make([]string, 0)
	for _, endpoint := range strings.Split(rawEndpoints, ",") {
		if endpoint = strings.TrimSpace(endpoint); endpoint != "" {
			endpoints = append(endpoints, endpoint)
		}
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("%s is set but contains no etcd endpoints", envExternalEtcdEndpoints)
	}
	_, prefix := getConfig()
	cfg := &externalEtcdConfig{
		endpoints: endpoints,
		user:      os.Getenv(envExternalEtcdUser),
		password:  os.Getenv(envExternalEtcdPassword),
		prefix:    prefix,
	}
	caPath := strings.TrimSpace(os.Getenv(envExternalEtcdCACert))
	certPath := strings.TrimSpace(os.Getenv(envExternalEtcdClientCert))
	keyPath := strings.TrimSpace(os.Getenv(envExternalEtcdClientKey))
	if caPath != "" || certPath != "" || keyPath != "" {
		if caPath == "" {
			return nil, fmt.Errorf("%s is required when external etcd TLS is configured", envExternalEtcdCACert)
		}
		caPEM, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("read external etcd CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("external etcd CA %q contains no valid certificate", caPath)
		}
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
		if certPath != "" || keyPath != "" {
			if certPath == "" || keyPath == "" {
				return nil, fmt.Errorf("%s and %s must be set together", envExternalEtcdClientCert, envExternalEtcdClientKey)
			}
			cert, err := tls.LoadX509KeyPair(certPath, keyPath)
			if err != nil {
				return nil, fmt.Errorf("load external etcd client certificate: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		cfg.tlsConfig = tlsCfg
	}
	if (cfg.user == "") != (cfg.password == "") {
		return nil, fmt.Errorf("%s and %s must be set together", envExternalEtcdUser, envExternalEtcdPassword)
	}
	return cfg, nil
}

type externalEtcdWriter struct {
	log    logr.Logger
	client *clientv3.Client
	prefix string

	// Cached health probe, guarded by probeMu. healthy() is called from
	// readiness paths, so it must not issue an etcd RPC on every call.
	probeMu   sync.Mutex
	hasProbe  bool
	lastProbe time.Time
	lastOK    bool
}

func newExternalEtcdWriter(log logr.Logger, cfg *externalEtcdConfig) (*externalEtcdWriter, error) {
	client, err := clientv3.New(clientv3.Config{
		Endpoints:   cfg.endpoints,
		DialTimeout: externalEtcdDialTimeout,
		Username:    cfg.user,
		Password:    cfg.password,
		TLS:         cfg.tlsConfig,
	})
	if err != nil {
		return nil, fmt.Errorf("create external etcd client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), externalEtcdDialTimeout)
	defer cancel()
	if _, err := client.Get(ctx, kineKey(cfg.prefix, externalEtcdGuardKey)); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("connect to external etcd: %w", err)
	}
	return &externalEtcdWriter{log: log, client: client, prefix: cfg.prefix}, nil
}

func (w *externalEtcdWriter) Close() error {
	if w == nil || w.client == nil {
		return nil
	}
	return w.client.Close()
}

func (w *externalEtcdWriter) sync(ctx context.Context, resources *kine.TransferredResources) (int64, error) {
	logical, err := kine.MarshalTransferredResources(resources)
	if err != nil {
		return 0, err
	}
	desired := make(map[string][]byte, len(logical))
	for key, value := range logical {
		desired[kineKey(w.prefix, key)] = value
	}
	for attempt := 0; attempt < externalEtcdRetries; attempt++ {
		ok, revision, err := w.trySync(ctx, desired)
		if err != nil {
			return 0, err
		}
		if ok {
			return revision, nil
		}
	}
	return 0, fmt.Errorf("external etcd configuration graph changed concurrently after %d attempts", externalEtcdRetries)
}

func (w *externalEtcdWriter) trySync(ctx context.Context, desired map[string][]byte) (bool, int64, error) {
	reqCtx, cancel := context.WithTimeout(ctx, externalEtcdRequestTimeout)
	defer cancel()

	prefixWithSlash := kineKey(w.prefix, "")
	resp, err := w.client.Get(reqCtx, prefixWithSlash, clientv3.WithPrefix())
	if err != nil {
		return false, 0, fmt.Errorf("list external etcd configuration: %w", err)
	}
	guardKey := kineKey(w.prefix, externalEtcdGuardKey)
	guardRev := int64(0)
	guardPresent := false
	current := make(map[string][]byte, len(resp.Kvs))
	for _, kv := range resp.Kvs {
		key := string(kv.Key)
		if key == guardKey {
			guardPresent = true
			guardRev = kv.ModRevision
			value := string(kv.Value)
			if value != externalEtcdGuardValue && value != externalEtcdLegacyGuard {
				return false, 0, fmt.Errorf("unsupported pingsix graph protocol value %q at %s", value, guardKey)
			}
			continue
		}
		relative := strings.TrimPrefix(key, prefixWithSlash)
		if relative != key && isMetadataKey(relative) {
			continue
		}
		kind, _, ok := strings.Cut(relative, "/")
		if !ok || !externalEtcdResourceKinds[kind] {
			return false, 0, fmt.Errorf("foreign etcd key %q under pingsix prefix is not supported; use a dedicated pingsix prefix", key)
		}
		current[key] = kv.Value
	}

	var puts, deletes []string
	for key, value := range desired {
		if existing, ok := current[key]; !ok || !bytes.Equal(existing, value) {
			puts = append(puts, key)
		}
	}
	for key := range current {
		if _, ok := desired[key]; !ok {
			deletes = append(deletes, key)
		}
	}
	sort.Strings(puts)
	sort.Strings(deletes)
	// Large graphs commit in several chunk-sized transactions, so intermediate
	// revisions are visible to PingSIX. Order puts by dependency (SSL and
	// upstream before the service and route referencing them; deletes already
	// sort after all puts) so every intermediate revision stays as valid as
	// possible — a route whose service or upstream has not landed yet is the
	// failure mode to avoid first.
	sort.SliceStable(puts, func(i, j int) bool {
		return externalEtcdKindRank(puts[i], prefixWithSlash) < externalEtcdKindRank(puts[j], prefixWithSlash)
	})
	if len(puts) == 0 && len(deletes) == 0 && guardPresent {
		// Nothing changed: do not wait for PingSIX publication, since its watch
		// only advances observed_revision on matching prefix events.
		return true, 0, nil
	}

	ops := make([]clientv3.Op, 0, 1+len(puts)+len(deletes))
	ops = append(ops, clientv3.OpPut(guardKey, externalEtcdGuardValue))
	for _, key := range puts {
		ops = append(ops, clientv3.OpPut(key, string(desired[key])))
	}
	for _, key := range deletes {
		ops = append(ops, clientv3.OpDelete(key))
	}

	// etcd's default max-txn-ops is 128. Apply puts before deletes and update
	// the guard in every chunk. Updates small enough for the first chunk
	// commit as one atomic transaction in a single revision; larger graphs
	// commit chunk by chunk, and the dependency ordering above keeps each
	// intermediate revision as valid as possible (PingSIX additionally keeps
	// serving the last valid graph if an intermediate one is rejected).
	var lastRevision int64
	for start := 0; start < len(ops); start += externalEtcdMaxTxnOps {
		end := start + externalEtcdMaxTxnOps
		if end > len(ops) {
			end = len(ops)
		}
		chunk := ops[start:end]
		hasGuard := false
		for _, op := range chunk {
			if bytes.Equal(op.KeyBytes(), []byte(guardKey)) {
				hasGuard = true
				break
			}
		}
		if !hasGuard {
			chunk = append([]clientv3.Op{clientv3.OpPut(guardKey, externalEtcdGuardValue)}, chunk...)
		}
		txnResp, err := w.client.Txn(reqCtx).
			If(clientv3.Compare(clientv3.ModRevision(guardKey), "=", guardRev)).
			Then(chunk...).
			Commit()
		if err != nil {
			if strings.Contains(err.Error(), "unsupported transaction") {
				// Compatibility fallback for etcd API implementations that only
				// support single-operation transactions (for example the legacy
				// in-process adapter). Real etcd uses the atomic transaction above.
				w.log.Info("external etcd endpoint does not support multi-op transactions; applying operations sequentially")
				for _, op := range chunk {
					switch {
					case op.IsPut():
						putResp, putErr := w.client.Put(reqCtx, string(op.KeyBytes()), string(op.ValueBytes()))
						if putErr != nil {
							return false, 0, fmt.Errorf("sequential external etcd put: %w", putErr)
						}
						if putResp.Header != nil {
							lastRevision = putResp.Header.Revision
						}
					case op.IsDelete():
						delResp, delErr := w.client.Delete(reqCtx, string(op.KeyBytes()))
						if delErr != nil {
							return false, 0, fmt.Errorf("sequential external etcd delete: %w", delErr)
						}
						if delResp.Header != nil {
							lastRevision = delResp.Header.Revision
						}
					}
				}
				// The sequential fallback bypassed the CAS compare, so the
				// guard revision we read at the start of this attempt is
				// stale for the next chunk. Refresh it, or every following
				// chunk fails its compare and the sync degenerates into
				// retry-by-retry progress.
				guardRev, err = w.guardModRevision(reqCtx)
				if err != nil {
					return false, 0, fmt.Errorf("read external etcd guard revision after sequential fallback: %w", err)
				}
				continue
			}
			return false, 0, fmt.Errorf("commit external etcd graph transaction: %w", err)
		}
		if !txnResp.Succeeded {
			return false, 0, nil
		}
		if txnResp.Header != nil {
			guardRev = txnResp.Header.Revision
			lastRevision = txnResp.Header.Revision
		}
	}
	return true, lastRevision, nil
}

func isMetadataKey(relative string) bool {
	leaf := relative
	if idx := strings.LastIndex(relative, "/"); idx >= 0 {
		leaf = relative[idx+1:]
	}
	return strings.HasPrefix(leaf, ".")
}

// externalEtcdKindRank ranks resource kinds by dependency order for chunked
// commits: dependencies (ssl, upstream) before dependents (service, route).
func externalEtcdKindRank(key, prefixWithSlash string) int {
	kind, _, _ := strings.Cut(strings.TrimPrefix(key, prefixWithSlash), "/")
	switch kind {
	case "ssls":
		return 0
	case "upstreams":
		return 1
	case "services":
		return 2
	case "routes":
		return 3
	default: // global_rules and anything else: independent of the graph above
		return 4
	}
}

// guardModRevision returns the current mod revision of the graph guard key
// (0 when the guard has never been written).
func (w *externalEtcdWriter) guardModRevision(ctx context.Context) (int64, error) {
	resp, err := w.client.Get(ctx, kineKey(w.prefix, externalEtcdGuardKey))
	if err != nil {
		return 0, err
	}
	if len(resp.Kvs) == 0 {
		return 0, nil
	}
	return resp.Kvs[0].ModRevision, nil
}

const (
	externalEtcdProbeTimeout  = time.Second
	externalEtcdProbeInterval = 5 * time.Second
)

// healthy probes etcd reachability with a single-key read, cached for
// externalEtcdProbeInterval so readiness checks stay cheap. A dead external
// etcd otherwise looks permanently healthy: the writer keeps running and no
// sync is attempted until the next change, so the in-process flags alone
// cannot detect the outage.
func (w *externalEtcdWriter) healthy() bool {
	if w == nil || w.client == nil {
		return false
	}
	w.probeMu.Lock()
	defer w.probeMu.Unlock()
	if w.hasProbe && time.Since(w.lastProbe) < externalEtcdProbeInterval {
		return w.lastOK
	}
	ctx, cancel := context.WithTimeout(context.Background(), externalEtcdProbeTimeout)
	defer cancel()
	_, err := w.client.Get(ctx, kineKey(w.prefix, externalEtcdGuardKey))
	w.hasProbe = true
	w.lastProbe = time.Now()
	w.lastOK = err == nil
	return w.lastOK
}
