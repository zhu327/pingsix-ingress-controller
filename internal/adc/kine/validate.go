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

package kine

import (
	"crypto"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math"
	"sort"
	"strings"

	adctypes "github.com/apache/apisix-ingress-controller/api/adc"
)

// ResourceIssue describes one PingSIX incompatibility attributed to a concrete
// ADC resource. ResourceType/ResourceID match the values stored in the ADC
// cache so the controller can attach a failure condition to the owning
// Kubernetes resource.
type ResourceIssue struct {
	ResourceType string
	ResourceID   string
	ResourceName string
	Message      string
}

func (i ResourceIssue) Error() string {
	name := i.ResourceName
	if name == "" {
		name = i.ResourceID
	}
	return fmt.Sprintf("%s %q: %s", i.ResourceType, name, i.Message)
}

// PingSIXValidationError carries every issue found in one resource snapshot.
type PingSIXValidationError struct {
	Issues []ResourceIssue
}

func (e *PingSIXValidationError) Error() string {
	if e == nil || len(e.Issues) == 0 {
		return ""
	}
	parts := make([]string, 0, len(e.Issues))
	for _, issue := range e.Issues {
		parts = append(parts, issue.Error())
	}
	return "pingsix validation failed: " + strings.Join(parts, "; ")
}

// ValidateResourcesForPingSIX performs controller-side validation equivalent
// to the parts of PingSIX's schema/whole-graph validation that would otherwise
// reject the whole configuration after it reached the data plane.
func ValidateResourcesForPingSIX(resources *adctypes.Resources) *PingSIXValidationError {
	if resources == nil {
		return nil
	}
	var issues []ResourceIssue
	seen := map[string]map[string]bool{}

	add := func(kind, id, name, format string, args ...any) {
		if id == "" {
			id = name
		}
		issues = append(issues, ResourceIssue{
			ResourceType: kind,
			ResourceID:   id,
			ResourceName: name,
			Message:      fmt.Sprintf(format, args...),
		})
	}
	checkID := func(kind, id, name string) {
		if id == "" {
			add(kind, id, name, "resource id is empty")
			return
		}
		if strings.Contains(id, "/") {
			add(kind, id, name, "resource id %q must not contain '/'", id)
			return
		}
		if seen[kind] == nil {
			seen[kind] = map[string]bool{}
		}
		if seen[kind][id] {
			add(kind, id, name, "duplicate resource id %q", id)
		}
		seen[kind][id] = true
	}

	if len(resources.ConsumerGroups) > 0 {
		add(adctypes.TypeConsumer, "consumer_groups", "consumer_groups", "consumer groups are not supported by pingsix")
	}
	for _, consumer := range resources.Consumers {
		if consumer == nil {
			continue
		}
		id := consumer.Username
		if id == "" {
			id = consumer.Name
		}
		add(adctypes.TypeConsumer, id, consumer.Name, "consumers are not supported by pingsix; auth credentials must be configured inline on the route/service")
	}
	for pluginName := range resources.PluginMetadata {
		add(adctypes.TypePluginMetadata, pluginName, pluginName, "plugin_metadata is not supported by pingsix")
	}

	// Track route groups for matchit conflict detection: host group -> pattern -> route label.
	routeGroups := map[string]map[string]string{}
	addRoutePattern := func(route *adctypes.Route, routeID string, hosts []string) {
		uris, err := convertPingSIXURIs(route.Uris)
		if err != nil {
			return
		}
		groups := []string{"<no-host>"}
		if len(hosts) > 0 {
			groups = groups[:0]
			for _, host := range hosts {
				h := strings.ToLower(host)
				if strings.HasPrefix(h, "*") {
					groups = append(groups, "wildcard:"+h[1:])
				} else {
					groups = append(groups, "exact:"+h)
				}
			}
		}
		for _, group := range groups {
			if routeGroups[group] == nil {
				routeGroups[group] = map[string]string{}
			}
			for _, uri := range uris {
				routeGroups[group][uri] = routeID
			}
		}
	}

	for _, svc := range resources.Services {
		if svc == nil {
			continue
		}
		svcID := generateServiceID(svc)
		svcName := svc.Name
		checkID(adctypes.TypeService, svcID, svcName)

		if len(svc.StreamRoutes) > 0 {
			add(adctypes.TypeService, svcID, svcName, "stream routes (TCP/UDP/TLS) are not supported by pingsix")
		}
		if len(svc.Upstreams) == 0 && svc.Upstream == nil {
			add(adctypes.TypeService, svcID, svcName, "service has no upstream")
		}
		if svc.Upstream != nil {
			validatePingSIXUpstream(svc.Upstream, adctypes.TypeService, svcID, svcName, true, add)
		}
		for _, upstream := range svc.Upstreams {
			if upstream == nil {
				add(adctypes.TypeService, svcID, svcName, "service contains a nil named upstream")
				continue
			}
			upID := upstream.ID
			if upID == "" && upstream.Name != "" {
				upID = sha1Hash(upstream.Name)
			}
			if upID == "" {
				add(adctypes.TypeService, svcID, svcName, "named upstream has an empty id and name")
			}
			validatePingSIXUpstream(upstream, adctypes.TypeService, svcID, svcName, true, add)
		}
		validatePingSIXPlugins(svc.Plugins, adctypes.TypeService, svcID, svcName, add)

		for _, route := range svc.Routes {
			if route == nil {
				continue
			}
			routeID := generateRouteID(route, svc)
			routeName := route.Name
			checkID(adctypes.TypeRoute, routeID, routeName)
			validatePingSIXRoute(route, routeID, routeName, svc.Hosts, add, addRoutePattern)
		}
	}

	for _, ssl := range resources.SSLs {
		if ssl == nil {
			continue
		}
		sslID := ssl.ID
		if sslID == "" {
			sslID = generateSSLID(ssl, 0)
		}
		sslName := ssl.Name
		checkID(adctypes.TypeSSL, sslID, sslName)
		validatePingSIXSSL(ssl, sslID, sslName, add, seen)
	}

	globalRuleNames := make([]string, 0, len(resources.GlobalRules))
	for name := range resources.GlobalRules {
		globalRuleNames = append(globalRuleNames, name)
	}
	sort.Strings(globalRuleNames)
	for _, name := range globalRuleNames {
		checkID(adctypes.TypeGlobalRule, name, name)
		validatePingSIXPlugins(adctypes.Plugins{name: resources.GlobalRules[name]}, adctypes.TypeGlobalRule, name, name, add)
	}

	// matchit conflict detection: identical pattern strings are grouped and
	// allowed, but overlapping parameter/catch-all shapes fail insertion.
	groups := make([]string, 0, len(routeGroups))
	for group := range routeGroups {
		groups = append(groups, group)
	}
	sort.Strings(groups)
	for _, group := range groups {
		patterns := make([]string, 0, len(routeGroups[group]))
		for pattern := range routeGroups[group] {
			patterns = append(patterns, pattern)
		}
		sort.Strings(patterns)
		for i := 0; i < len(patterns); i++ {
			for j := i + 1; j < len(patterns); j++ {
				if matchitPatternsConflict(patterns[i], patterns[j]) {
					routeID := routeGroups[group][patterns[j]]
					add(adctypes.TypeRoute, routeID, routeID, "route URI %q conflicts with %q in pingsix matcher", patterns[j], patterns[i])
				}
			}
		}
	}

	// Cross-group: an exact-host route and a wildcard-host route whose
	// wildcard also matches the exact hostname land in the same PingSIX
	// matcher, so their patterns must not conflict either. The per-group
	// pass above cannot see this pair.
	sortedPatterns := func(group string) []string {
		patterns := make([]string, 0, len(routeGroups[group]))
		for pattern := range routeGroups[group] {
			patterns = append(patterns, pattern)
		}
		sort.Strings(patterns)
		return patterns
	}
	for _, exactGroup := range groups {
		if !strings.HasPrefix(exactGroup, "exact:") {
			continue
		}
		exactHost := strings.TrimPrefix(exactGroup, "exact:")
		for _, wildcardGroup := range groups {
			if !strings.HasPrefix(wildcardGroup, "wildcard:") {
				continue
			}
			suffix := strings.TrimPrefix(wildcardGroup, "wildcard:")
			if len(exactHost) <= len(suffix) || !strings.HasSuffix(exactHost, suffix) {
				continue
			}
			for _, exactPattern := range sortedPatterns(exactGroup) {
				for _, wildcardPattern := range sortedPatterns(wildcardGroup) {
					if matchitPatternsConflict(exactPattern, wildcardPattern) {
						routeID := routeGroups[wildcardGroup][wildcardPattern]
						add(adctypes.TypeRoute, routeID, routeID, "route URI %q conflicts with %q in pingsix matcher", wildcardPattern, exactPattern)
					}
				}
			}
		}
	}
	if len(issues) == 0 {
		return nil
	}
	return &PingSIXValidationError{Issues: issues}
}

func validatePingSIXRoute(route *adctypes.Route, routeID, routeName string, serviceHosts []string, add func(string, string, string, string, ...any), addRoutePattern func(*adctypes.Route, string, []string)) {
	if len(route.Vars) > 0 {
		add(adctypes.TypeRoute, routeID, routeName, "route uses vars/header/query/regex predicates, which pingsix does not support")
	}
	if len(route.RemoteAddrs) > 0 {
		add(adctypes.TypeRoute, routeID, routeName, "route uses remote_addrs, which pingsix does not support")
	}
	if route.FilterFunc != "" {
		add(adctypes.TypeRoute, routeID, routeName, "route uses filter_func, which pingsix does not support")
	}
	if len(route.Uris) == 0 {
		add(adctypes.TypeRoute, routeID, routeName, "route uri/uris is required")
	} else if _, err := convertPingSIXURIs(route.Uris); err != nil {
		add(adctypes.TypeRoute, routeID, routeName, "%v", err)
	}
	if route.Priority != nil {
		if *route.Priority < 0 || *route.Priority > math.MaxUint32 {
			add(adctypes.TypeRoute, routeID, routeName, "priority %d is outside pingsix u32 range", *route.Priority)
		}
	}
	if err := validatePingSIXTimeout(route.Timeout); err != nil {
		add(adctypes.TypeRoute, routeID, routeName, "%v", err)
	}
	validatePingSIXPlugins(route.Plugins, adctypes.TypeRoute, routeID, routeName, add)
	hosts := route.Hosts
	if len(hosts) == 0 {
		hosts = serviceHosts
	}
	addRoutePattern(route, routeID, hosts)
}

func validatePingSIXUpstream(up *adctypes.Upstream, ownerType, ownerID, ownerName string, requireNodes bool, add func(string, string, string, string, ...any)) {
	if up == nil {
		return
	}
	if len(up.Nodes) == 0 {
		if requireNodes {
			add(ownerType, ownerID, ownerName, "upstream nodes cannot be empty (pingsix requires at least one node)")
		}
	} else {
		enabled := 0
		seenAddr := map[string]bool{}
		for _, node := range up.Nodes {
			if node.Host == "" {
				add(ownerType, ownerID, ownerName, "upstream node host cannot be empty")
				continue
			}
			if node.Port < 1 || node.Port > 65535 {
				add(ownerType, ownerID, ownerName, "upstream node %s has invalid port %d", node.Host, node.Port)
			}
			if node.Priority < -128 || node.Priority > 127 {
				add(ownerType, ownerID, ownerName, "upstream node %s priority %d is outside i8 range", node.Host, node.Priority)
			}
			if node.Weight < 0 {
				add(ownerType, ownerID, ownerName, "upstream node %s weight %d cannot be negative", node.Host, node.Weight)
			}
			if node.Weight > 0 {
				enabled++
			}
			// Duplicate addresses collapse to one map entry during transfer
			// regardless of weight, so detect them for disabled nodes too.
			addr := fmt.Sprintf("%s:%d", strings.ToLower(node.Host), node.Port)
			if seenAddr[addr] {
				add(ownerType, ownerID, ownerName, "upstream has duplicate node address %s", addr)
			}
			seenAddr[addr] = true
		}
		if requireNodes && enabled == 0 {
			add(ownerType, ownerID, ownerName, "upstream has no enabled nodes (all weights are zero)")
		}
	}
	switch up.Type {
	case "", adctypes.Roundrobin, adctypes.Random, adctypes.Chash, adctypes.Ketama:
	default:
		add(ownerType, ownerID, ownerName, "upstream load balancer type %q is not supported by pingsix", up.Type)
	}
	switch up.HashOn {
	case "", "vars", "header", "cookie":
	default:
		add(ownerType, ownerID, ownerName, "upstream hash_on %q is not supported by pingsix", up.HashOn)
	}
	switch up.Scheme {
	case "", "http", "https", "grpc", "grpcs":
	default:
		add(ownerType, ownerID, ownerName, "upstream scheme %q is not supported by pingsix", up.Scheme)
	}
	switch up.PassHost {
	case "", "pass", "rewrite", "node":
	default:
		add(ownerType, ownerID, ownerName, "upstream pass_host %q is not supported by pingsix", up.PassHost)
	}
	if up.PassHost == "rewrite" && up.UpstreamHost == "" {
		add(ownerType, ownerID, ownerName, "upstream_host is required when pass_host is rewrite")
	}
	if up.ServiceName != "" || up.DiscoveryType != "" || len(up.DiscoveryArgs) > 0 {
		add(ownerType, ownerID, ownerName, "upstream service discovery is not supported by pingsix")
	}
	if up.Retries != nil && (*up.Retries < 0 || *up.Retries > math.MaxUint32) {
		add(ownerType, ownerID, ownerName, "upstream retries %d is outside pingsix range", *up.Retries)
	}
	if up.RetryTimeout != nil && *up.RetryTimeout < 0 {
		add(ownerType, ownerID, ownerName, "upstream retry_timeout cannot be negative")
	}
	if err := validatePingSIXTimeout(up.Timeout); err != nil {
		add(ownerType, ownerID, ownerName, "%v", err)
	}
	if up.TLS != nil {
		if up.TLS.Cert == "" || up.TLS.Key == "" {
			add(ownerType, ownerID, ownerName, "upstream tls client_cert and client_key are both required")
		} else if err := validatePEMKeyPair(up.TLS.Cert, up.TLS.Key); err != nil {
			add(ownerType, ownerID, ownerName, "upstream tls: %v", err)
		}
	}
	if up.Checks != nil {
		validatePingSIXHealthCheck(up.Checks, ownerType, ownerID, ownerName, add)
	}
}

func validatePingSIXHealthCheck(hc *adctypes.UpstreamHealthCheck, ownerType, ownerID, ownerName string, add func(string, string, string, string, ...any)) {
	if hc == nil {
		return
	}
	if hc.Passive != nil {
		checkStatuses := func(field string, statuses []int) {
			if len(statuses) == 0 {
				return
			}
			seen := map[int]bool{}
			for _, status := range statuses {
				if status < 200 || status > 599 {
					add(ownerType, ownerID, ownerName, "passive health check %s status %d is out of range [200,599]", field, status)
				}
				if seen[status] {
					add(ownerType, ownerID, ownerName, "passive health check %s contains duplicate status %d", field, status)
				}
				seen[status] = true
			}
		}
		checkStatuses("healthy.http_statuses", hc.Passive.Healthy.HTTPStatuses)
		checkStatuses("unhealthy.http_statuses", hc.Passive.Unhealthy.HTTPStatuses)
		for field, value := range map[string]int{
			"healthy.successes":       hc.Passive.Healthy.Successes,
			"unhealthy.tcp_failures":  hc.Passive.Unhealthy.TCPFailures,
			"unhealthy.timeouts":      hc.Passive.Unhealthy.Timeouts,
			"unhealthy.http_failures": hc.Passive.Unhealthy.HTTPFailures,
		} {
			if value > 254 {
				add(ownerType, ownerID, ownerName, "passive health check %s %d exceeds 254", field, value)
			}
		}
	}
	if hc.Active != nil {
		if hc.Active.Port != 0 && (hc.Active.Port < 1 || hc.Active.Port > 65535) {
			add(ownerType, ownerID, ownerName, "active health check port %d is invalid", hc.Active.Port)
		}
	}
}

func validatePingSIXSSL(ssl *adctypes.SSL, sslID, sslName string, add func(string, string, string, string, ...any), seen map[string]map[string]bool) {
	if ssl.Type != nil && *ssl.Type == adctypes.Client {
		add(adctypes.TypeSSL, sslID, sslName, "client ssl certificates are not supported by pingsix")
	}
	if ssl.Client != nil {
		add(adctypes.TypeSSL, sslID, sslName, "downstream mTLS client CA configuration is not supported by pingsix")
	}
	if len(ssl.SSLProtocols) > 0 {
		add(adctypes.TypeSSL, sslID, sslName, "ssl_protocols is not supported by pingsix")
	}
	if len(ssl.Certificates) == 0 {
		add(adctypes.TypeSSL, sslID, sslName, "ssl has no certificates")
	}
	if len(ssl.Certificates) > 1 {
		add(adctypes.TypeSSL, sslID, sslName, "multiple certificates per ssl are not supported by pingsix (duplicate SNI)")
	}
	if len(ssl.Snis) == 0 {
		add(adctypes.TypeSSL, sslID, sslName, "ssl snis cannot be empty")
	}
	if len(ssl.Certificates) == 1 {
		if err := validatePEMKeyPair(ssl.Certificates[0].Certificate, ssl.Certificates[0].Key); err != nil {
			add(adctypes.TypeSSL, sslID, sslName, "%v", err)
		}
	}
	if seen["sni"] == nil {
		seen["sni"] = map[string]bool{}
	}
	for _, sni := range ssl.Snis {
		if err := validatePingSIXSSLSni(sni); err != nil {
			add(adctypes.TypeSSL, sslID, sslName, "%v", err)
			continue
		}
		key := strings.ToLower(sni)
		if seen["sni"][key] {
			add(adctypes.TypeSSL, sslID, sslName, "duplicate SNI %q across ssl resources", sni)
		}
		seen["sni"][key] = true
	}
}

func validatePingSIXSSLSni(sni string) error {
	if sni == "" {
		return fmt.Errorf("sni cannot be empty")
	}
	if sni == "*" {
		return nil
	}
	if strings.Contains(sni, "*") {
		if !strings.HasPrefix(sni, "*.") || strings.Count(sni, "*") != 1 || strings.HasSuffix(sni, ".") || strings.HasPrefix(sni, "*..") || len(sni) <= 2 {
			return fmt.Errorf("unsupported wildcard SNI %q for pingsix; use '*' or '*.example.com'", sni)
		}
	}
	return nil
}

func validatePEMKeyPair(certPEM, keyPEM string) error {
	if strings.TrimSpace(certPEM) == "" {
		return fmt.Errorf("certificate is empty")
	}
	if strings.TrimSpace(keyPEM) == "" {
		return fmt.Errorf("private key is empty")
	}
	block, _ := pem.Decode([]byte(certPEM))
	if block == nil || block.Type != "CERTIFICATE" {
		return fmt.Errorf("certificate is not valid PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("certificate cannot be parsed: %w", err)
	}
	keyBlock, _ := pem.Decode([]byte(keyPEM))
	if keyBlock == nil {
		return fmt.Errorf("private key is not valid PEM")
	}
	var key any
	switch keyBlock.Type {
	case "PRIVATE KEY":
		key, err = x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(keyBlock.Bytes)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(keyBlock.Bytes)
	default:
		return fmt.Errorf("unsupported private key PEM type %q", keyBlock.Type)
	}
	if err != nil {
		return fmt.Errorf("private key cannot be parsed: %w", err)
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return fmt.Errorf("private key does not implement crypto.Signer")
	}
	certPub, err := x509.MarshalPKIXPublicKey(cert.PublicKey)
	if err != nil {
		return fmt.Errorf("certificate public key cannot be encoded: %w", err)
	}
	keyPub, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil {
		return fmt.Errorf("private key public key cannot be encoded: %w", err)
	}
	if string(certPub) != string(keyPub) {
		return fmt.Errorf("certificate and private key do not match")
	}
	return nil
}

// pingsixPluginNames is the fail-closed allowlist of plugins the targeted
// PingSIX build provides. It must be kept in sync with that build's plugin
// catalog when the targeted version changes: a missing entry rejects valid
// configuration, an extra entry lets config through that PingSIX will then
// reject as a whole graph.
var pingsixPluginNames = map[string]bool{
	"client-control":     true,
	"exit-transformer":   true,
	"request-id":         true,
	"fault-injection":    true,
	"cors":               true,
	"ip-restriction":     true,
	"uri-blocker":        true,
	"ai-proxy":           true,
	"request-validation": true,
	"csrf":               true,
	"basic-auth":         true,
	"jwt-auth":           true,
	"key-auth":           true,
	"proxy-cache":        true,
	"proxy-rewrite":      true,
	"api-breaker":        true,
	"proxy-mirror":       true,
	"limit-conn":         true,
	"limit-count":        true,
	"limit-req":          true,
	"brotli":             true,
	"gzip":               true,
	"redirect":           true,
	"response-rewrite":   true,
	"grpc-web":           true,
	"prometheus":         true,
	"echo":               true,
	"file-logger":        true,
	"traffic-split":      true,
}

func validatePingSIXPlugins(plugins adctypes.Plugins, ownerType, ownerID, ownerName string, add func(string, string, string, string, ...any)) {
	names := make([]string, 0, len(plugins))
	for name := range plugins {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, rawName := range names {
		name := rawName
		if name == "cache" {
			name = "proxy-cache"
		}
		if !pingsixPluginNames[name] {
			add(ownerType, ownerID, ownerName, "plugin %q is not supported by pingsix", rawName)
			continue
		}
		cfg, err := pluginConfigObject(plugins[rawName])
		if err != nil {
			add(ownerType, ownerID, ownerName, "plugin %q: %v", name, err)
			continue
		}
		switch name {
		case "basic-auth":
			if str(cfg["username"]) == "" || str(cfg["password"]) == "" {
				add(ownerType, ownerID, ownerName, "plugin basic-auth requires inline username and password (APISIX consumer credentials are not supported by pingsix)")
			}
		case "key-auth":
			if str(cfg["key"]) == "" && len(stringSlice(cfg["keys"])) == 0 {
				add(ownerType, ownerID, ownerName, "plugin key-auth requires inline key or keys (APISIX consumer credentials are not supported by pingsix)")
			}
		case "jwt-auth":
			if str(cfg["secret"]) == "" && str(cfg["public_key"]) == "" {
				add(ownerType, ownerID, ownerName, "plugin jwt-auth requires inline secret or public_key (APISIX consumer credentials are not supported by pingsix)")
			}
		case "csrf":
			if str(cfg["key"]) == "" {
				add(ownerType, ownerID, ownerName, "plugin csrf requires inline key")
			}
		}
	}
}

func pluginConfigObject(value any) (map[string]any, error) {
	if value == nil {
		return nil, fmt.Errorf("plugin configuration must be an object, got null")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("plugin configuration cannot be serialized: %w", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("plugin configuration must be a JSON object")
	}
	return obj, nil
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func stringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// matchitPatternsConflict reports whether two patterns cannot coexist in one
// PingSIX matcher. This is a deliberately conservative heuristic: a catch-all
// or differently-named parameter occupying the same segment position as any
// other pattern is treated as a conflict even where a priority-arbitrated
// matcher might have served both. Failing closed here matches the rest of
// the PingSIX validation contract; revisit only with PingSIX-side evidence.
func matchitPatternsConflict(a, b string) bool {
	if a == b {
		return false
	}
	as := splitPatternSegments(a)
	bs := splitPatternSegments(b)
	min := len(as)
	if len(bs) < min {
		min = len(bs)
	}
	for i := 0; i < min; i++ {
		ak := patternSegmentKind(as[i])
		bk := patternSegmentKind(bs[i])
		if ak == segmentStatic || bk == segmentStatic {
			if as[i] != bs[i] {
				return false
			}
			continue
		}
		if ak == segmentCatchAll || bk == segmentCatchAll || as[i] != bs[i] {
			return true
		}
	}
	return false
}

const (
	segmentStatic = iota
	segmentParam
	segmentCatchAll
)

func splitPatternSegments(pattern string) []string {
	trimmed := strings.TrimPrefix(pattern, "/")
	if trimmed == "" {
		return []string{""}
	}
	return strings.Split(trimmed, "/")
}

func patternSegmentKind(seg string) int {
	if strings.HasPrefix(seg, "{*") {
		return segmentCatchAll
	}
	if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
		return segmentParam
	}
	return segmentStatic
}
