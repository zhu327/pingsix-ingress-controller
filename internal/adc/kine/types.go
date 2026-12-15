package kine

import (
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"

	"github.com/apache/apisix-ingress-controller/api/adc"
)

// NODE_KEY_REGEX for validating node keys
var NODE_KEY_REGEX = regexp.MustCompile(`^[a-zA-Z0-9\.\-_:\[\]]+$`)

// Method represents HTTP methods
type Method string

const (
	MethodGET     Method = "GET"
	MethodPOST    Method = "POST"
	MethodPUT     Method = "PUT"
	MethodDELETE  Method = "DELETE"
	MethodPATCH   Method = "PATCH"
	MethodHEAD    Method = "HEAD"
	MethodOPTIONS Method = "OPTIONS"
)

// SelectionType represents upstream selection algorithms
type SelectionType string

const (
	SelectionTypeRoundRobin SelectionType = "roundrobin"
	SelectionTypeRandom     SelectionType = "random"
	SelectionTypeFnv        SelectionType = "fnv"
	SelectionTypeKetama     SelectionType = "ketama"
)

// ActiveCheckType represents active health check types
type ActiveCheckType string

const (
	ActiveCheckTypeTCP   ActiveCheckType = "tcp"
	ActiveCheckTypeHTTP  ActiveCheckType = "http"
	ActiveCheckTypeHTTPS ActiveCheckType = "https"
)

// PassiveCheckType represents passive health check types
type PassiveCheckType string

const (
	PassiveCheckTypeTCP   PassiveCheckType = "tcp"
	PassiveCheckTypeHTTP  PassiveCheckType = "http"
	PassiveCheckTypeHTTPS PassiveCheckType = "https"
)

// UpstreamHashOn represents upstream hash on options
type UpstreamHashOn string

const (
	UpstreamHashOnVars   UpstreamHashOn = "vars"
	UpstreamHashOnHead   UpstreamHashOn = "head"
	UpstreamHashOnCookie UpstreamHashOn = "cookie"
)

// UpstreamScheme represents upstream schemes
type UpstreamScheme string

const (
	UpstreamSchemeHTTP  UpstreamScheme = "http"
	UpstreamSchemeHTTPS UpstreamScheme = "https"
	UpstreamSchemeGRPC  UpstreamScheme = "grpc"
	UpstreamSchemeGRPCS UpstreamScheme = "grpcs"
)

// UpstreamPassHost represents upstream pass host options
type UpstreamPassHost string

const (
	UpstreamPassHostPass    UpstreamPassHost = "pass"
	UpstreamPassHostRewrite UpstreamPassHost = "rewrite"
	UpstreamPassHostNode    UpstreamPassHost = "node"
)

// Timeout represents timeout configuration
type Timeout struct {
	Connect int `json:"connect,omitempty"`
	Send    int `json:"send,omitempty"`
	Read    int `json:"read,omitempty"`
}

// Route represents an APISIX route
type Route struct {
	adc.Metadata `json:",inline"`

	URI        *string        `json:"uri,omitempty"`
	URIs       []string       `json:"uris,omitempty"`
	Methods    []Method       `json:"methods,omitempty"`
	Host       *string        `json:"host,omitempty"`
	Hosts      []string       `json:"hosts,omitempty"`
	Priority   uint32         `json:"priority,omitempty"`
	Plugins    map[string]any `json:"plugins,omitempty"`
	Upstream   *Upstream      `json:"upstream,omitempty"`
	UpstreamID *string        `json:"upstream_id,omitempty"`
	ServiceID  *string        `json:"service_id,omitempty"`
	Timeout    *Timeout       `json:"timeout,omitempty"`

	// EnableWebsocket enables or disables websocket support for this route,
	// matching pingsix's `enable_websocket` field (defaults to false).
	EnableWebsocket bool `json:"enable_websocket,omitempty"`
}

// Validate validates the Route
func (r *Route) Validate() error {
	if r.URI == nil && len(r.URIs) == 0 {
		return fmt.Errorf("uri or uris is required")
	}

	if r.UpstreamID == nil && r.ServiceID == nil && r.Upstream == nil {
		return fmt.Errorf("upstream, upstream_id, or service_id is required")
	}

	if r.Upstream != nil {
		if err := r.Upstream.Validate(); err != nil {
			return err
		}
	}

	if r.Timeout != nil {
		if err := r.Timeout.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// GetHosts returns the hosts for the route
func (r *Route) GetHosts() []string {
	if r.Host != nil {
		return []string{*r.Host}
	}
	return r.Hosts
}

// GetURIs returns the URIs for the route
func (r *Route) GetURIs() []string {
	if r.URI != nil {
		return []string{*r.URI}
	}
	return r.URIs
}

// GetPriority returns the priority with default value
func (r *Route) GetPriority() uint32 {
	if r.Priority == 0 {
		return 0 // default priority
	}
	return r.Priority
}

// Nodes is the legacy map form of upstream nodes kept for cache/deepcopy
// compatibility. Wire encoding uses the canonical list form accepted by
// PingSIX (see Upstream.MarshalJSON) so node priorities and IPv6 addresses
// are preserved.
type Nodes map[string]uint32

// PingSIXNode is the canonical PingSIX upstream node list entry.
type PingSIXNode struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Weight   uint32 `json:"weight"`
	Priority int8   `json:"priority,omitempty"`
}

// UpstreamTLS is PingSIX's upstream mTLS client certificate pair.
type UpstreamTLS struct {
	ClientCert string `json:"client_cert"`
	ClientKey  string `json:"client_key"`
}

// Upstream represents an APISIX upstream
type Upstream struct {
	adc.Metadata `json:",inline"`

	Retries      *uint32          `json:"retries,omitempty"`
	RetryTimeout *uint64          `json:"retry_timeout,omitempty"`
	Timeout      *Timeout         `json:"timeout,omitempty"`
	Nodes        Nodes            `json:"-"`
	NodePriority map[string]int8  `json:"-"`
	Type         SelectionType    `json:"type,omitempty"`
	Checks       *HealthCheck     `json:"checks,omitempty"`
	HashOn       UpstreamHashOn   `json:"hash_on,omitempty"`
	Key          string           `json:"key,omitempty"`
	Scheme       UpstreamScheme   `json:"scheme,omitempty"`
	PassHost     UpstreamPassHost `json:"pass_host,omitempty"`
	UpstreamHost *string          `json:"upstream_host,omitempty"`
	TLS          *UpstreamTLS     `json:"tls,omitempty"`
}

// MarshalJSON emits the canonical PingSIX list-form nodes while keeping the
// remaining fields identical to the struct wire shape.
func (u Upstream) MarshalJSON() ([]byte, error) {
	type upstreamJSON struct {
		adc.Metadata
		Retries      *uint32          `json:"retries,omitempty"`
		RetryTimeout *uint64          `json:"retry_timeout,omitempty"`
		Timeout      *Timeout         `json:"timeout,omitempty"`
		Nodes        []PingSIXNode    `json:"nodes"`
		Type         SelectionType    `json:"type,omitempty"`
		Checks       *HealthCheck     `json:"checks,omitempty"`
		HashOn       UpstreamHashOn   `json:"hash_on,omitempty"`
		Key          string           `json:"key,omitempty"`
		Scheme       UpstreamScheme   `json:"scheme,omitempty"`
		PassHost     UpstreamPassHost `json:"pass_host,omitempty"`
		UpstreamHost *string          `json:"upstream_host,omitempty"`
		TLS          *UpstreamTLS     `json:"tls,omitempty"`
	}
	nodes := make([]PingSIXNode, 0, len(u.Nodes))
	keys := make([]string, 0, len(u.Nodes))
	for key := range u.Nodes {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		host, port, err := splitNodeKey(key)
		if err != nil {
			return nil, fmt.Errorf("invalid upstream node key %q: %w", key, err)
		}
		nodes = append(nodes, PingSIXNode{
			Host:     host,
			Port:     port,
			Weight:   u.Nodes[key],
			Priority: u.NodePriority[key],
		})
	}
	return json.Marshal(upstreamJSON{
		Metadata:     u.Metadata,
		Retries:      u.Retries,
		RetryTimeout: u.RetryTimeout,
		Timeout:      u.Timeout,
		Nodes:        nodes,
		Type:         u.Type,
		Checks:       u.Checks,
		HashOn:       u.HashOn,
		Key:          u.Key,
		Scheme:       u.Scheme,
		PassHost:     u.PassHost,
		UpstreamHost: u.UpstreamHost,
		TLS:          u.TLS,
	})
}

// UnmarshalJSON is the symmetric counterpart of MarshalJSON: it decodes the
// canonical list-form nodes back into the map representation the cache and
// differ work with, so a round trip through JSON loses neither weights nor
// priorities. Without it the map fields (tagged `json:"-"`) would silently
// decode as empty.
func (u *Upstream) UnmarshalJSON(data []byte) error {
	type upstreamJSON struct {
		adc.Metadata
		Retries      *uint32          `json:"retries,omitempty"`
		RetryTimeout *uint64          `json:"retry_timeout,omitempty"`
		Timeout      *Timeout         `json:"timeout,omitempty"`
		Nodes        []PingSIXNode    `json:"nodes"`
		Type         SelectionType    `json:"type,omitempty"`
		Checks       *HealthCheck     `json:"checks,omitempty"`
		HashOn       UpstreamHashOn   `json:"hash_on,omitempty"`
		Key          string           `json:"key,omitempty"`
		Scheme       UpstreamScheme   `json:"scheme,omitempty"`
		PassHost     UpstreamPassHost `json:"pass_host,omitempty"`
		UpstreamHost *string          `json:"upstream_host,omitempty"`
		TLS          *UpstreamTLS     `json:"tls,omitempty"`
	}
	var decoded upstreamJSON
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var nodes Nodes
	var priorities map[string]int8
	if len(decoded.Nodes) > 0 {
		nodes = make(Nodes, len(decoded.Nodes))
		for _, n := range decoded.Nodes {
			key := net.JoinHostPort(n.Host, strconv.Itoa(n.Port))
			nodes[key] = n.Weight
			if n.Priority != 0 {
				if priorities == nil {
					priorities = make(map[string]int8)
				}
				priorities[key] = n.Priority
			}
		}
	}
	*u = Upstream{
		Metadata:     decoded.Metadata,
		Retries:      decoded.Retries,
		RetryTimeout: decoded.RetryTimeout,
		Timeout:      decoded.Timeout,
		Nodes:        nodes,
		NodePriority: priorities,
		Type:         decoded.Type,
		Checks:       decoded.Checks,
		HashOn:       decoded.HashOn,
		Key:          decoded.Key,
		Scheme:       decoded.Scheme,
		PassHost:     decoded.PassHost,
		UpstreamHost: decoded.UpstreamHost,
		TLS:          decoded.TLS,
	}
	return nil
}

func splitNodeKey(key string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(key)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, fmt.Errorf("invalid port: %w", err)
	}
	return host, port, nil
}

// Validate validates the Upstream
func (u *Upstream) Validate() error {
	if len(u.Nodes) == 0 {
		return fmt.Errorf("nodes cannot be empty")
	}

	// Validate node keys
	for key := range u.Nodes {
		if !NODE_KEY_REGEX.MatchString(key) {
			return fmt.Errorf("invalid node key: %s", key)
		}
		if _, _, err := splitNodeKey(key); err != nil {
			return fmt.Errorf("invalid node key %s: %w", key, err)
		}
	}

	if u.PassHost == UpstreamPassHostRewrite && u.UpstreamHost == nil {
		return fmt.Errorf("upstream_host is required when pass_host is rewrite")
	}

	if u.Checks != nil {
		if err := u.Checks.Validate(); err != nil {
			return err
		}
	}

	if u.Timeout != nil {
		if err := u.Timeout.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// GetKey returns the key with default value
func (u *Upstream) GetKey() string {
	if u.Key == "" {
		return "uri"
	}
	return u.Key
}

// HealthCheck represents health check configuration
type HealthCheck struct {
	Active  *ActiveCheck  `json:"active,omitempty"`
	Passive *PassiveCheck `json:"passive,omitempty"`
}

// Validate validates the HealthCheck
func (h *HealthCheck) Validate() error {
	if h.Active != nil {
		if err := h.Active.Validate(); err != nil {
			return err
		}
	}
	if h.Passive != nil {
		if err := h.Passive.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// PassiveCheck represents passive health check configuration
type PassiveCheck struct {
	Type      PassiveCheckType  `json:"type,omitempty"`
	Healthy   *PassiveHealthy   `json:"healthy,omitempty"`
	Unhealthy *PassiveUnhealthy `json:"unhealthy,omitempty"`
}

// Validate validates the PassiveCheck
func (p *PassiveCheck) Validate() error {
	if p.Healthy != nil {
		if err := validatePassiveHTTPStatuses("healthy.http_statuses", p.Healthy.HTTPStatuses); err != nil {
			return err
		}
		if p.Healthy.Successes > 254 {
			return fmt.Errorf("healthy.successes cannot exceed 254, got %d", p.Healthy.Successes)
		}
	}
	if p.Unhealthy != nil {
		if err := validatePassiveHTTPStatuses("unhealthy.http_statuses", p.Unhealthy.HTTPStatuses); err != nil {
			return err
		}
		if p.Unhealthy.TCPFailures > 254 {
			return fmt.Errorf("unhealthy.tcp_failures cannot exceed 254, got %d", p.Unhealthy.TCPFailures)
		}
		if p.Unhealthy.Timeouts > 254 {
			return fmt.Errorf("unhealthy.timeouts cannot exceed 254, got %d", p.Unhealthy.Timeouts)
		}
		if p.Unhealthy.HTTPFailures > 254 {
			return fmt.Errorf("unhealthy.http_failures cannot exceed 254, got %d", p.Unhealthy.HTTPFailures)
		}
	}
	return nil
}

// validatePassiveHTTPStatuses validates that each status code is in [200, 599]
// and that there are no duplicates. Empty statuses are allowed (kine intentional
// deviation: empty means use pingsix defaults).
func validatePassiveHTTPStatuses(field string, statuses []uint32) error {
	if len(statuses) == 0 {
		return nil
	}
	seen := make(map[uint32]struct{}, len(statuses))
	for _, status := range statuses {
		if status < 200 || status > 599 {
			return fmt.Errorf("%s status code %d out of range [200, 599]", field, status)
		}
		if _, ok := seen[status]; ok {
			return fmt.Errorf("%s contains duplicate status code %d", field, status)
		}
		seen[status] = struct{}{}
	}
	return nil
}

// convertPassiveCheckType converts ADC passive check type to Kine PassiveCheckType,
// normalizing empty/unknown values to http (matching pingsix default).
func convertPassiveCheckType(checkType string) PassiveCheckType {
	switch checkType {
	case "tcp":
		return PassiveCheckTypeTCP
	case string(ActiveCheckTypeHTTP):
		return PassiveCheckTypeHTTP
	case string(ActiveCheckTypeHTTPS):
		return PassiveCheckTypeHTTPS
	default:
		return PassiveCheckTypeHTTP
	}
}

// ActiveCheck represents active health check configuration
type ActiveCheck struct {
	Type                   ActiveCheckType `json:"type,omitempty"`
	Timeout                uint32          `json:"timeout,omitempty"`
	HTTPPath               string          `json:"http_path,omitempty"`
	Host                   *string         `json:"host,omitempty"`
	Port                   *uint32         `json:"port,omitempty"`
	HTTPSVerifyCertificate bool            `json:"https_verify_certificate,omitempty"`
	ReqHeaders             []string        `json:"req_headers,omitempty"`
	Healthy                *Health         `json:"healthy,omitempty"`
	Unhealthy              *Unhealthy      `json:"unhealthy,omitempty"`
}

// Validate validates the ActiveCheck
func (a *ActiveCheck) Validate() error {
	if a.Unhealthy != nil {
		return a.Unhealthy.Validate()
	}
	return nil
}

// GetTimeout returns the timeout with default value
func (a *ActiveCheck) GetTimeout() uint32 {
	if a.Timeout == 0 {
		return 1
	}
	return a.Timeout
}

// GetHTTPPath returns the HTTP path with default value
func (a *ActiveCheck) GetHTTPPath() string {
	if a.HTTPPath == "" {
		return "/"
	}
	return a.HTTPPath
}

// GetHTTPSVerifyCertificate returns the HTTPS verify certificate with default value
func (a *ActiveCheck) GetHTTPSVerifyCertificate() bool {
	return a.HTTPSVerifyCertificate // default is true in the original code
}

// PassiveHealthy represents passive healthy check configuration
type PassiveHealthy struct {
	HTTPStatuses []uint32 `json:"http_statuses,omitempty"`
	Successes    uint32   `json:"successes,omitempty"`
}

// PassiveUnhealthy represents passive unhealthy check configuration
type PassiveUnhealthy struct {
	HTTPStatuses []uint32 `json:"http_statuses,omitempty"`
	TCPFailures  uint32   `json:"tcp_failures,omitempty"`
	Timeouts     uint32   `json:"timeouts,omitempty"`
	HTTPFailures uint32   `json:"http_failures,omitempty"`
}

// Health represents healthy check configuration
type Health struct {
	Interval     uint32   `json:"interval,omitempty"`
	HTTPStatuses []uint32 `json:"http_statuses,omitempty"`
	Successes    uint32   `json:"successes,omitempty"`
}

// GetInterval returns the interval with default value
func (h *Health) GetInterval() uint32 {
	if h.Interval == 0 {
		return 1
	}
	return h.Interval
}

// GetHTTPStatuses returns the HTTP statuses with default values
func (h *Health) GetHTTPStatuses() []uint32 {
	if len(h.HTTPStatuses) == 0 {
		return []uint32{200, 302}
	}
	return h.HTTPStatuses
}

// GetSuccesses returns the successes with default value
func (h *Health) GetSuccesses() uint32 {
	if h.Successes == 0 {
		return 2
	}
	return h.Successes
}

// Unhealthy represents unhealthy check configuration
type Unhealthy struct {
	HTTPFailures uint32 `json:"http_failures,omitempty"`
	TCPFailures  uint32 `json:"tcp_failures,omitempty"`
}

// Validate validates the Unhealthy
func (u *Unhealthy) Validate() error {
	return nil
}

// GetHTTPFailures returns the HTTP failures with default value
func (u *Unhealthy) GetHTTPFailures() uint32 {
	if u.HTTPFailures == 0 {
		return 5
	}
	return u.HTTPFailures
}

// GetTCPFailures returns the TCP failures with default value
func (u *Unhealthy) GetTCPFailures() uint32 {
	if u.TCPFailures == 0 {
		return 2
	}
	return u.TCPFailures
}

// Service represents an APISIX service
type Service struct {
	adc.Metadata `json:",inline"`

	Plugins    map[string]any `json:"plugins,omitempty"`
	Upstream   *Upstream      `json:"upstream,omitempty"`
	UpstreamID *string        `json:"upstream_id,omitempty"`
	Hosts      []string       `json:"hosts,omitempty"`
}

// Validate validates the Service
func (s *Service) Validate() error {
	if s.UpstreamID == nil && s.Upstream == nil {
		return fmt.Errorf("upstream or upstream_id is required")
	}

	if s.Upstream != nil {
		return s.Upstream.Validate()
	}

	return nil
}

// GlobalRule represents an APISIX global rule
type GlobalRule struct {
	ID      string         `json:"id,omitempty"`
	Plugins map[string]any `json:"plugins,omitempty"`
}

// Validate validates the GlobalRule
func (g *GlobalRule) Validate() error {
	return nil
}

// SSL represents an APISIX SSL certificate
type SSL struct {
	adc.Metadata `json:",inline"`

	Cert string   `json:"cert"`
	Key  string   `json:"key"`
	SNIs []string `json:"snis"`
}

// Validate validates the SSL
func (s *SSL) Validate() error {
	if len(s.SNIs) == 0 {
		return fmt.Errorf("snis cannot be empty")
	}
	if s.Cert == "" {
		return fmt.Errorf("cert is required")
	}
	if s.Key == "" {
		return fmt.Errorf("key is required")
	}
	return nil
}

// Validate validates the Timeout
func (t *Timeout) Validate() error {
	return nil
}
