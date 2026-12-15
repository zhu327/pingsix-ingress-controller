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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	envPingSIXStatusURLs   = "PINGSIX_STATUS_URLS"
	envPingSIXStatusAPIKey = "PINGSIX_STATUS_API_KEY"
	envPingSIXStatusTime   = "PINGSIX_STATUS_TIMEOUT"

	defaultPingSIXStatusTimeout = 15 * time.Second
	defaultPingSIXStatusPoll    = 200 * time.Millisecond
)

// pingSIXStatusChecker optionally verifies that every configured PingSIX data
// plane observed and accepted the etcd revision written by the controller.
type pingSIXStatusChecker struct {
	urls    []string
	apiKey  string
	timeout time.Duration
	client  *http.Client
}

type pingSIXConfigStatus struct {
	ObservedRevision  *int64 `json:"observed_revision"`
	PublishedRevision *int64 `json:"published_revision"`
	Connected         bool   `json:"connected"`
	Degraded          bool   `json:"degraded"`
	DegradedReason    string `json:"degraded_reason"`
	ErrorKind         string `json:"error_kind"`
	LastError         string `json:"last_error"`
	Ready             bool   `json:"ready"`
}

func newPingSIXStatusCheckerFromEnv() (*pingSIXStatusChecker, error) {
	raw := strings.TrimSpace(os.Getenv(envPingSIXStatusURLs))
	if raw == "" {
		return nil, nil
	}
	urls := make([]string, 0)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parsed, err := url.Parse(entry)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, fmt.Errorf("invalid %s entry %q", envPingSIXStatusURLs, entry)
		}
		base := strings.TrimRight(entry, "/")
		if !strings.HasSuffix(base, "/status/config") {
			base += "/status/config"
		}
		urls = append(urls, base)
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("%s is set but contains no valid URLs", envPingSIXStatusURLs)
	}
	timeout := defaultPingSIXStatusTimeout
	if rawTimeout := strings.TrimSpace(os.Getenv(envPingSIXStatusTime)); rawTimeout != "" {
		parsed, err := time.ParseDuration(rawTimeout)
		if err != nil || parsed <= 0 {
			return nil, fmt.Errorf("invalid %s %q", envPingSIXStatusTime, rawTimeout)
		}
		timeout = parsed
	}
	return &pingSIXStatusChecker{
		urls:    urls,
		apiKey:  os.Getenv(envPingSIXStatusAPIKey),
		timeout: timeout,
		client:  &http.Client{Timeout: 3 * time.Second},
	}, nil
}

func (c *pingSIXStatusChecker) fetch(ctx context.Context, target string) (*pingSIXConfigStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if c.apiKey != "" {
		req.Header.Set("x-api-key", c.apiKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var status pingSIXConfigStatus
	if err := json.Unmarshal(body, &status); err != nil {
		return nil, fmt.Errorf("decode status response: %w", err)
	}
	return &status, nil
}

// statusProblem renders everything a not-yet-published status knows that
// explains why: the revision lag plus any error the data plane itself
// reported, so a timeout surfaces the data plane's reason instead of only
// "observed < required".
func statusProblem(status *pingSIXConfigStatus, revision int64) string {
	observed := int64(-1)
	if status.ObservedRevision != nil {
		observed = *status.ObservedRevision
	}
	parts := []string{fmt.Sprintf("observed revision %d < required %d", observed, revision)}
	if status.ErrorKind != "" {
		parts = append(parts, "error_kind="+status.ErrorKind)
	}
	if status.LastError != "" {
		parts = append(parts, "last_error="+status.LastError)
	}
	if status.DegradedReason != "" {
		parts = append(parts, "degraded_reason="+status.DegradedReason)
	}
	return strings.Join(parts, "; ")
}

func (c *pingSIXStatusChecker) waitObserved(ctx context.Context, revision int64) error {
	if c == nil || len(c.urls) == 0 || revision <= 0 {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	problems := map[string]string{}
	for {
		// Fetch every data plane concurrently: one slow or black-holed URL
		// (3s client timeout each) must not serialize the whole poll round
		// and eat the wait budget before the other URLs are even asked.
		type fetchOutcome struct {
			status *pingSIXConfigStatus
			err    error
		}
		outcomes := make([]fetchOutcome, len(c.urls))
		var wg sync.WaitGroup
		for i, target := range c.urls {
			wg.Add(1)
			go func(i int, target string) {
				defer wg.Done()
				status, err := c.fetch(waitCtx, target)
				outcomes[i] = fetchOutcome{status: status, err: err}
			}(i, target)
		}
		wg.Wait()

		allOK := true
		for i, target := range c.urls {
			status, err := outcomes[i].status, outcomes[i].err
			if err != nil {
				problems[target] = err.Error()
				allOK = false
				continue
			}
			if status.ObservedRevision == nil || *status.ObservedRevision < revision {
				problems[target] = statusProblem(status, revision)
				allOK = false
				continue
			}
			// The data plane has seen this revision and reports an error
			// state for it (candidate_invalid or any other kind): fail fast
			// with its reason instead of burning the whole timeout. Errors
			// reported while still behind the revision are carried in
			// problems above and surface if the wait times out.
			if status.ErrorKind != "" {
				return fmt.Errorf("pingsix %s rejected configuration at revision %d (error_kind=%s): %s", target, revision, status.ErrorKind, status.LastError)
			}
			delete(problems, target)
		}
		if allOK && len(problems) == 0 {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("timed out waiting for pingsix configuration publication at revision %d: %v", revision, problems)
		case <-time.After(defaultPingSIXStatusPoll):
		}
	}
}
