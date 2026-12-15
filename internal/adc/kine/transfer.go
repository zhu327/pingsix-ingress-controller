package kine

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"

	"github.com/apache/apisix-ingress-controller/api/adc"
)

// TransferService converts an ADC Service to Kine Service and Routes
func TransferService(adcSvc *adc.Service) (*Service, []*Route, []*Upstream, error) {
	if adcSvc == nil {
		return nil, nil, nil, fmt.Errorf("adc service is nil")
	}

	if len(adcSvc.StreamRoutes) > 0 {
		return nil, nil, nil, fmt.Errorf("stream routes are not supported by pingsix")
	}

	// Ignore Upstreams, only use Upstream
	if adcSvc.Upstream == nil {
		return nil, nil, nil, fmt.Errorf("adc service upstream is nil")
	}

	upstream, err := convertUpstreamWithMode(adcSvc.Upstream, adcSvc, true)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to convert service %s upstream: %w", adcSvc.Name, err)
	}

	// Convert ADC Service to Kine Service
	kineSvc := &Service{
		Metadata: adc.Metadata{
			ID:     generateServiceID(adcSvc),
			Name:   adcSvc.Name,
			Desc:   adcSvc.Desc,
			Labels: copyLabels(adcSvc.Labels),
		},
		Plugins:  convertPlugins(adcSvc.Plugins),
		Upstream: upstream,
		Hosts:    copyStringSlice(adcSvc.Hosts),
	}

	// Convert ADC Routes to Kine Routes
	kineRoutes := make([]*Route, 0, len(adcSvc.Routes))
	for _, adcRoute := range adcSvc.Routes {
		kineRoute, err := convertRoute(adcRoute, adcSvc)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to convert route: %w", err)
		}
		kineRoutes = append(kineRoutes, kineRoute)
	}

	// Convert ADC Upstream to Kine Upstream
	kineUpstreams := make([]*Upstream, 0, len(adcSvc.Upstreams))
	if adcSvc.Upstreams != nil {
		for _, adcUpstream := range adcSvc.Upstreams {
			kineUpstream, err := convertUpstreamWithMode(adcUpstream, adcSvc, true)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("failed to convert service %s upstream: %w", adcSvc.Name, err)
			}
			if kineUpstream.ID == "" {
				return nil, nil, nil, fmt.Errorf("service %s has an upstream with an empty id", adcSvc.Name)
			}
			kineUpstreams = append(kineUpstreams, kineUpstream)
		}
	}

	return kineSvc, kineRoutes, kineUpstreams, nil
}

// generateServiceID generates service ID from name using SHA1
func generateServiceID(adcSvc *adc.Service) string {
	if adcSvc.ID != "" {
		return adcSvc.ID
	}
	return sha1Hash(adcSvc.Name)
}

// generateRouteID generates route ID from service name and route name using SHA1
func generateRouteID(adcRoute *adc.Route, adcSvc *adc.Service) string {
	if adcRoute.ID != "" {
		return adcRoute.ID
	}
	return sha1Hash(adcSvc.Name + "." + adcRoute.Name)
}

// sha1Hash generates SHA1 hash of the input string
func sha1Hash(input string) string {
	hash := sha1.New()
	hash.Write([]byte(input))
	return hex.EncodeToString(hash.Sum(nil))
}

// convertRoute converts an ADC Route to Kine Route
func convertRoute(adcRoute *adc.Route, adcSvc *adc.Service) (*Route, error) {
	if adcRoute == nil {
		return nil, fmt.Errorf("adc route is nil")
	}
	if len(adcRoute.Vars) > 0 {
		return nil, fmt.Errorf("route %s uses vars/header/query/regex predicates, which pingsix does not support", adcRoute.Name)
	}
	if len(adcRoute.RemoteAddrs) > 0 {
		return nil, fmt.Errorf("route %s uses remote_addrs, which pingsix does not support", adcRoute.Name)
	}
	if adcRoute.FilterFunc != "" {
		return nil, fmt.Errorf("route %s uses filter_func, which pingsix does not support", adcRoute.Name)
	}
	uris, err := convertPingSIXURIs(adcRoute.Uris)
	if err != nil {
		return nil, fmt.Errorf("route %s: %w", adcRoute.Name, err)
	}
	if err := validatePingSIXTimeout(adcRoute.Timeout); err != nil {
		return nil, fmt.Errorf("route %s timeout: %w", adcRoute.Name, err)
	}

	kineRoute := &Route{
		Metadata: adc.Metadata{
			ID:     generateRouteID(adcRoute, adcSvc),
			Name:   adcRoute.Name,
			Desc:   adcRoute.Desc,
			Labels: copyLabels(adcRoute.Labels),
		},
		URIs:    uris,
		Methods: convertMethods(adcRoute.Methods),
		Hosts:   copyStringSlice(adcRoute.Hosts),
		Plugins: convertPlugins(adcRoute.Plugins),
		Timeout: convertTimeout(adcRoute.Timeout),
	}

	// Convert enable_websocket (ADC uses *bool, Kine uses bool defaulting to false)
	if adcRoute.EnableWebsocket != nil {
		kineRoute.EnableWebsocket = *adcRoute.EnableWebsocket
	}

	// Set ServiceID to reference the parent service
	serviceID := generateServiceID(adcSvc)
	kineRoute.ServiceID = &serviceID

	// Convert priority. PingSIX exposes priority as u32; the translator
	// compresses Gateway API's wider priority bitfield in pingsix mode before
	// it reaches this point, so any remaining out-of-range value is rejected
	// instead of silently wrapping.
	if adcRoute.Priority != nil {
		if *adcRoute.Priority < 0 || *adcRoute.Priority > math.MaxUint32 {
			return nil, fmt.Errorf("route %s priority %d is outside pingsix u32 range", adcRoute.Name, *adcRoute.Priority)
		}
		kineRoute.Priority = uint32(*adcRoute.Priority)
	}

	return kineRoute, nil
}

// convertPingSIXURIs converts APISIX URI patterns to the matchit syntax used
// by PingSIX. Regex routes and unsupported wildcard forms fail closed rather
// than being silently misinterpreted.
func convertPingSIXURIs(uris []string) ([]string, error) {
	if len(uris) == 0 {
		return nil, fmt.Errorf("uris cannot be empty")
	}
	converted := make([]string, 0, len(uris))
	for _, uri := range uris {
		if uri == "" {
			return nil, fmt.Errorf("uri cannot be empty")
		}
		if strings.HasPrefix(uri, "~") {
			return nil, fmt.Errorf("regex uri %q is not supported by pingsix", uri)
		}
		if strings.Contains(uri, "\\") {
			return nil, fmt.Errorf("escaped uri pattern %q is not supported by pingsix", uri)
		}
		// Existing matchit-style patterns are accepted as-is.
		if strings.Contains(uri, "{*") || strings.Contains(uri, "{") {
			if err := validateMatchitPattern(uri); err != nil {
				return nil, err
			}
			converted = append(converted, uri)
			continue
		}
		switch {
		case uri == "/*":
			converted = append(converted, "/{*p}")
		case strings.HasSuffix(uri, "/*"):
			prefix := strings.TrimSuffix(uri, "/*")
			if strings.Contains(prefix, "*") {
				return nil, fmt.Errorf("wildcard uri %q is not supported by pingsix", uri)
			}
			converted = append(converted, prefix+"/{*p}")
		case strings.Contains(uri, "*"):
			return nil, fmt.Errorf("wildcard uri %q is not supported by pingsix; only a trailing /* is supported", uri)
		default:
			if !strings.HasPrefix(uri, "/") {
				return nil, fmt.Errorf("uri %q must start with '/'", uri)
			}
			converted = append(converted, uri)
		}
	}
	return converted, nil
}

func validateMatchitPattern(pattern string) error {
	if !strings.HasPrefix(pattern, "/") {
		return fmt.Errorf("uri %q must start with '/'", pattern)
	}
	if strings.Contains(pattern, "*/") || strings.Count(pattern, "*") > strings.Count(pattern, "{*") {
		return fmt.Errorf("uri %q has an unsupported wildcard", pattern)
	}
	depth := 0
	start := -1
	for i, r := range pattern {
		switch r {
		case '{':
			if depth > 0 {
				return fmt.Errorf("uri %q has nested parameters", pattern)
			}
			depth = 1
			start = i
		case '}':
			if depth != 1 || i == start+1 {
				return fmt.Errorf("uri %q has an invalid parameter", pattern)
			}
			param := pattern[start+1 : i]
			if strings.HasPrefix(param, "*") {
				if len(param) < 2 {
					return fmt.Errorf("uri %q has an empty catch-all parameter", pattern)
				}
				if i != len(pattern)-1 {
					return fmt.Errorf("catch-all parameter in %q must be at the end", pattern)
				}
			} else if strings.ContainsAny(param, "*/") {
				return fmt.Errorf("uri %q has an invalid parameter name", pattern)
			}
			depth = 0
			start = -1
		}
	}
	if depth != 0 {
		return fmt.Errorf("uri %q has an unterminated parameter", pattern)
	}
	return nil
}

// convertUpstream converts ADC Upstream to Kine Upstream
func convertUpstream(adcUpstream *adc.Upstream, adcSvc *adc.Service) (*Upstream, error) {
	return convertUpstreamWithMode(adcUpstream, adcSvc, true)
}

func convertUpstreamWithMode(adcUpstream *adc.Upstream, adcSvc *adc.Service, requireNodes bool) (*Upstream, error) {
	if adcUpstream == nil {
		return nil, fmt.Errorf("adc upstream is nil")
	}
	if adcUpstream.ServiceName != "" || adcUpstream.DiscoveryType != "" || len(adcUpstream.DiscoveryArgs) > 0 {
		return nil, fmt.Errorf("upstream service discovery is not supported by pingsix")
	}
	switch adcUpstream.Type {
	case "", adc.Roundrobin, adc.Random, adc.Chash, adc.Ketama:
	default:
		return nil, fmt.Errorf("upstream load balancer type %q is not supported by pingsix", adcUpstream.Type)
	}
	switch adcUpstream.HashOn {
	case "", "vars", "header", "cookie":
	default:
		return nil, fmt.Errorf("upstream hash_on %q is not supported by pingsix", adcUpstream.HashOn)
	}
	switch adcUpstream.Scheme {
	case "", "http", "https", "grpc", "grpcs":
	default:
		return nil, fmt.Errorf("upstream scheme %q is not supported by pingsix", adcUpstream.Scheme)
	}
	switch adcUpstream.PassHost {
	case "", "pass", "rewrite", "node":
	default:
		return nil, fmt.Errorf("upstream pass_host %q is not supported by pingsix", adcUpstream.PassHost)
	}
	if adcUpstream.PassHost == "rewrite" && adcUpstream.UpstreamHost == "" {
		return nil, fmt.Errorf("upstream_host is required when pass_host is rewrite")
	}
	if err := validatePingSIXTimeout(adcUpstream.Timeout); err != nil {
		return nil, err
	}
	if requireNodes && len(adcUpstream.Nodes) == 0 {
		return nil, fmt.Errorf("upstream nodes cannot be empty")
	}
	enabled := false
	seenNodes := map[string]bool{}
	for _, node := range adcUpstream.Nodes {
		if node.Host == "" {
			return nil, fmt.Errorf("upstream node host cannot be empty")
		}
		if node.Port < 1 || node.Port > 65535 {
			return nil, fmt.Errorf("upstream node %s port %d is invalid", node.Host, node.Port)
		}
		if node.Weight < 0 {
			return nil, fmt.Errorf("upstream node %s weight %d cannot be negative", node.Host, node.Weight)
		}
		// Nodes collapse into a host:port map below; a duplicate address would
		// silently keep only the last entry (which might be the disabled one),
		// so reject it instead of guessing which node the user meant.
		addr := net.JoinHostPort(node.Host, strconv.Itoa(node.Port))
		if seenNodes[addr] {
			return nil, fmt.Errorf("upstream has duplicate node address %s", addr)
		}
		seenNodes[addr] = true
		if node.Weight > 0 {
			enabled = true
		}
		if node.Priority < -128 || node.Priority > 127 {
			return nil, fmt.Errorf("upstream node %s priority %d is outside i8 range", node.Host, node.Priority)
		}
	}
	if requireNodes && !enabled {
		return nil, fmt.Errorf("upstream has no enabled nodes (all weights are zero)")
	}

	// Generate upstream ID if not provided
	upstreamID := adcUpstream.ID
	if upstreamID == "" && adcUpstream.Name != "" {
		upstreamID = sha1Hash(adcUpstream.Name)
	}

	nodes, priorities := convertNodesWithPriority(adcUpstream.Nodes)
	kineUpstream := &Upstream{
		Metadata: adc.Metadata{
			ID:     upstreamID,
			Name:   adcUpstream.Name,
			Desc:   adcUpstream.Desc,
			Labels: copyLabels(adcSvc.Labels),
		},
		Nodes:        nodes,
		NodePriority: priorities,
		Type:         convertUpstreamType(adcUpstream.Type),
		HashOn:       convertHashOn(adcUpstream.HashOn),
		Key:          adcUpstream.Key,
		Scheme:       convertScheme(adcUpstream.Scheme),
		PassHost:     convertPassHost(adcUpstream.PassHost),
		Timeout:      convertTimeout(adcUpstream.Timeout),
		Checks:       convertHealthCheck(adcUpstream.Checks),
	}

	if adcUpstream.TLS != nil {
		if adcUpstream.TLS.Cert == "" || adcUpstream.TLS.Key == "" {
			return nil, fmt.Errorf("upstream tls client_cert and client_key are both required")
		}
		kineUpstream.TLS = &UpstreamTLS{
			ClientCert: adcUpstream.TLS.Cert,
			ClientKey:  adcUpstream.TLS.Key,
		}
	}

	// Convert retries
	if adcUpstream.Retries != nil {
		if *adcUpstream.Retries < 0 || *adcUpstream.Retries > math.MaxUint32 {
			return nil, fmt.Errorf("upstream retries %d is outside pingsix range", *adcUpstream.Retries)
		}
		retries := uint32(*adcUpstream.Retries)
		kineUpstream.Retries = &retries
	}

	// Convert retry_timeout
	if adcUpstream.RetryTimeout != nil {
		if *adcUpstream.RetryTimeout < 0 {
			return nil, fmt.Errorf("upstream retry_timeout cannot be negative")
		}
		retryTimeout := uint64(math.Ceil(*adcUpstream.RetryTimeout))
		kineUpstream.RetryTimeout = &retryTimeout
	}

	// Convert upstream_host
	if adcUpstream.UpstreamHost != "" {
		kineUpstream.UpstreamHost = &adcUpstream.UpstreamHost
	}

	return kineUpstream, nil
}

// convertNodes converts ADC UpstreamNodes to Kine nodes map. Keys are
// canonical host:port (bracketed for IPv6) so PingSIX can parse them.
func convertNodes(adcNodes adc.UpstreamNodes) Nodes {
	nodes, _ := convertNodesWithPriority(adcNodes)
	return nodes
}

func convertNodesWithPriority(adcNodes adc.UpstreamNodes) (Nodes, map[string]int8) {
	nodes := make(Nodes, len(adcNodes))
	priorities := make(map[string]int8)
	for _, node := range adcNodes {
		key := net.JoinHostPort(node.Host, strconv.Itoa(node.Port))
		nodes[key] = uint32(node.Weight)
		if node.Priority != 0 {
			priorities[key] = int8(node.Priority)
		}
	}
	if len(priorities) == 0 {
		priorities = nil
	}
	return nodes, priorities
}

// convertUpstreamType converts ADC UpstreamType to Kine SelectionType
func convertUpstreamType(adcType adc.UpstreamType) SelectionType {
	switch adcType {
	case adc.Roundrobin:
		return SelectionTypeRoundRobin
	case adc.Random:
		return SelectionTypeRandom
	case adc.Chash:
		return SelectionTypeFnv
	case adc.Ketama:
		return SelectionTypeKetama
	case adc.LeastConn:
		return SelectionTypeRoundRobin // fallback
	case adc.Ewma:
		return SelectionTypeRoundRobin // fallback
	default:
		return SelectionTypeRoundRobin
	}
}

// convertHashOn converts ADC hash_on to Kine UpstreamHashOn
func convertHashOn(hashOn string) UpstreamHashOn {
	switch hashOn {
	case "vars":
		return UpstreamHashOnVars
	case "header":
		return UpstreamHashOnHead
	case "cookie":
		return UpstreamHashOnCookie
	default:
		return UpstreamHashOnVars
	}
}

// convertScheme converts ADC scheme to Kine UpstreamScheme
func convertScheme(scheme string) UpstreamScheme {
	switch scheme {
	case "http":
		return UpstreamSchemeHTTP
	case "https":
		return UpstreamSchemeHTTPS
	case "grpc":
		return UpstreamSchemeGRPC
	case "grpcs":
		return UpstreamSchemeGRPCS
	default:
		return UpstreamSchemeHTTP
	}
}

// convertPassHost converts ADC pass_host to Kine UpstreamPassHost
func convertPassHost(passHost string) UpstreamPassHost {
	switch passHost {
	case "pass":
		return UpstreamPassHostPass
	case "rewrite":
		return UpstreamPassHostRewrite
	case "node":
		return UpstreamPassHostNode
	default:
		return UpstreamPassHostPass
	}
}

// convertTimeout converts ADC Timeout to Kine Timeout. ADC timeouts are
// float64 since they may carry fractional seconds; the kine/PingSIX form is
// whole seconds, so positive fractional values are rounded up via math.Ceil
// to ensure sub-second timeouts (e.g. 500ms) are not truncated to 0 and omitted.
func convertTimeout(adcTimeout *adc.Timeout) *Timeout {
	if adcTimeout == nil {
		return nil
	}
	return &Timeout{
		Connect: convertTimeoutSeconds(adcTimeout.Connect),
		Send:    convertTimeoutSeconds(adcTimeout.Send),
		Read:    convertTimeoutSeconds(adcTimeout.Read),
	}
}

func convertTimeoutSeconds(v float64) int {
	if v <= 0 {
		return 0
	}
	return int(math.Ceil(v))
}

// convertHealthCheck converts ADC health check to Kine health check
func convertHealthCheck(adcCheck *adc.UpstreamHealthCheck) *HealthCheck {
	if adcCheck == nil || (adcCheck.Active == nil && adcCheck.Passive == nil) {
		return nil
	}

	kineCheck := &HealthCheck{}

	if adcCheck.Active != nil {
		kineCheck.Active = &ActiveCheck{
			Type:       convertActiveCheckType(adcCheck.Active.Type),
			Timeout:    uint32(adcCheck.Active.Timeout),
			HTTPPath:   adcCheck.Active.HTTPPath,
			ReqHeaders: copyStringSlice(adcCheck.Active.HTTPRequestHeaders),
		}

		// Convert host
		if adcCheck.Active.Host != "" {
			kineCheck.Active.Host = &adcCheck.Active.Host
		}

		// Convert port
		if adcCheck.Active.Port != 0 {
			port := uint32(adcCheck.Active.Port)
			kineCheck.Active.Port = &port
		}

		// Convert HTTPS verify certificate
		kineCheck.Active.HTTPSVerifyCertificate = adcCheck.Active.HTTPSVerifyCertificate

		// Convert healthy
		kineCheck.Active.Healthy = &Health{
			Interval:     uint32(adcCheck.Active.Healthy.Interval),
			HTTPStatuses: convertIntSliceToUint32(adcCheck.Active.Healthy.HTTPStatuses),
			Successes:    uint32(adcCheck.Active.Healthy.Successes),
		}

		// Convert unhealthy
		kineCheck.Active.Unhealthy = &Unhealthy{
			HTTPFailures: uint32(adcCheck.Active.Unhealthy.HTTPFailures),
			TCPFailures:  uint32(adcCheck.Active.Unhealthy.TCPFailures),
		}
	}

	if adcCheck.Passive != nil {
		kineCheck.Passive = convertPassiveCheck(adcCheck.Passive)
	}

	return kineCheck
}

// convertPassiveCheck converts ADC passive health check to Kine passive health check
func convertPassiveCheck(adcPassive *adc.UpstreamPassiveHealthCheck) *PassiveCheck {
	return &PassiveCheck{
		Type: convertPassiveCheckType(adcPassive.Type),
		Healthy: &PassiveHealthy{
			HTTPStatuses: convertIntSliceToUint32(adcPassive.Healthy.HTTPStatuses),
			Successes:    uint32(adcPassive.Healthy.Successes),
		},
		Unhealthy: &PassiveUnhealthy{
			HTTPStatuses: convertIntSliceToUint32(adcPassive.Unhealthy.HTTPStatuses),
			TCPFailures:  uint32(adcPassive.Unhealthy.TCPFailures),
			Timeouts:     uint32(adcPassive.Unhealthy.Timeouts),
			HTTPFailures: uint32(adcPassive.Unhealthy.HTTPFailures),
		},
	}
}

// convertActiveCheckType converts ADC active check type to Kine ActiveCheckType
func convertActiveCheckType(checkType string) ActiveCheckType {
	switch checkType {
	case "tcp":
		return ActiveCheckTypeTCP
	case "http":
		return ActiveCheckTypeHTTP
	case "https":
		return ActiveCheckTypeHTTPS
	default:
		return ActiveCheckTypeHTTP
	}
}

// convertMethods converts ADC methods to Kine methods
func convertMethods(adcMethods []string) []Method {
	methods := make([]Method, 0, len(adcMethods))
	for _, m := range adcMethods {
		methods = append(methods, Method(m))
	}
	return methods
}

// convertPlugins converts ADC plugins to Kine plugins
func convertPlugins(adcPlugins adc.Plugins) map[string]any {
	if adcPlugins == nil {
		return nil
	}
	plugins := make(map[string]any, len(adcPlugins))
	for k, v := range adcPlugins {
		name := k
		// APISIX still exposes the cache plugin under its legacy name; PingSIX
		// renamed it to proxy-cache with no alias.
		if k == "cache" {
			name = "proxy-cache"
		}
		plugins[name] = v
	}
	return plugins
}

// validatePingSIXTimeout rejects timeout objects PingSIX would fail to
// deserialize or validate. PingSIX requires all three fields to be present
// and within 1..86400 whole seconds.
func validatePingSIXTimeout(t *adc.Timeout) error {
	if t == nil {
		return nil
	}
	for name, value := range map[string]float64{
		"connect": t.Connect,
		"send":    t.Send,
		"read":    t.Read,
	} {
		if value <= 0 {
			return fmt.Errorf("%s timeout must be > 0 (all timeout fields are required by pingsix)", name)
		}
		seconds := math.Ceil(value)
		if seconds < 1 || seconds > 86400 {
			return fmt.Errorf("%s timeout %.3fs is outside pingsix range 1..86400 seconds", name, value)
		}
	}
	return nil
}

// copyLabels creates a copy of labels map
func copyLabels(labels map[string]string) map[string]string {
	if labels == nil {
		return nil
	}
	copied := make(map[string]string, len(labels))
	for k, v := range labels {
		copied[k] = v
	}
	return copied
}

// copyStringSlice creates a copy of string slice
func copyStringSlice(slice []string) []string {
	if slice == nil {
		return nil
	}
	copied := make([]string, len(slice))
	copy(copied, slice)
	return copied
}

// convertIntSliceToUint32 converts []int to []uint32
func convertIntSliceToUint32(intSlice []int) []uint32 {
	uint32Slice := make([]uint32, len(intSlice))
	for i, v := range intSlice {
		uint32Slice[i] = uint32(v)
	}
	return uint32Slice
}

// TransferSSL converts an ADC SSL to Kine SSL(s)
// Since ADC SSL supports multiple certificates and Kine SSL supports only one,
// this function returns multiple Kine SSLs if there are multiple certificates.
// Note: Kine does not support client certificates, so client-type SSLs are ignored.
func TransferSSL(adcSSL *adc.SSL) ([]*SSL, error) {
	if adcSSL == nil {
		return nil, fmt.Errorf("adc ssl is nil")
	}

	// PingSIX has no client-certificate SSL resource or downstream mTLS trust
	// configuration; reject instead of silently dropping security semantics.
	if adcSSL.Type != nil && *adcSSL.Type == adc.Client {
		return nil, fmt.Errorf("client ssl certificates are not supported by pingsix")
	}
	if adcSSL.Client != nil {
		return nil, fmt.Errorf("downstream mTLS client CA configuration is not supported by pingsix")
	}
	if len(adcSSL.SSLProtocols) > 0 {
		return nil, fmt.Errorf("ssl_protocols is not supported by pingsix")
	}
	if len(adcSSL.Certificates) == 0 {
		return nil, fmt.Errorf("adc ssl has no certificates")
	}
	if len(adcSSL.Certificates) > 1 {
		return nil, fmt.Errorf("multiple certificates per ssl are not supported by pingsix (duplicate SNI)")
	}
	if len(adcSSL.Snis) == 0 {
		return nil, fmt.Errorf("adc ssl has no snis")
	}

	kineSSL := &SSL{
		Metadata: adc.Metadata{
			ID:     generateSSLID(adcSSL, 0),
			Name:   adcSSL.Name,
			Desc:   adcSSL.Desc,
			Labels: copyLabels(adcSSL.Labels),
		},
		Cert: adcSSL.Certificates[0].Certificate,
		Key:  adcSSL.Certificates[0].Key,
		SNIs: copyStringSlice(adcSSL.Snis),
	}
	return []*SSL{kineSSL}, nil
}

// generateSSLID generates SSL ID
// If there's only one certificate and ID is provided, use it
// If there's only one certificate and no ID, use sha1(name)
// If there are multiple certificates, use sha1(name.index)
func generateSSLID(adcSSL *adc.SSL, index int) string {
	// If only one certificate and ID is provided, use it
	if len(adcSSL.Certificates) == 1 && adcSSL.ID != "" {
		return adcSSL.ID
	}

	// If only one certificate and no ID, generate from name
	if len(adcSSL.Certificates) == 1 && adcSSL.Name != "" {
		return sha1Hash(adcSSL.Name)
	}

	// Multiple certificates - append index to name
	if adcSSL.Name != "" {
		return sha1Hash(fmt.Sprintf("%s.%d", adcSSL.Name, index))
	}

	// Fallback: use ID with index
	if adcSSL.ID != "" {
		return fmt.Sprintf("%s-%d", adcSSL.ID, index)
	}

	// Last resort: generate from index
	return sha1Hash(fmt.Sprintf("ssl-%d", index))
}

// TransferGlobalRule converts an ADC GlobalRule to Kine GlobalRules
// Each plugin in the ADC GlobalRule becomes a separate Kine GlobalRule
// The plugin name is used as the ID
func TransferGlobalRule(adcGlobalRule adc.GlobalRule) []*GlobalRule {
	if len(adcGlobalRule) == 0 {
		return nil
	}

	kineGlobalRules := make([]*GlobalRule, 0, len(adcGlobalRule))

	// Each plugin becomes a separate GlobalRule
	for pluginName, pluginConfig := range adcGlobalRule {
		id := pluginName
		if id == "cache" {
			id = "proxy-cache"
		}
		kineGlobalRule := &GlobalRule{
			ID: id, // Use plugin name as ID
			Plugins: map[string]any{
				id: pluginConfig,
			},
		}
		kineGlobalRules = append(kineGlobalRules, kineGlobalRule)
	}

	return kineGlobalRules
}
