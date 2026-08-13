package kine

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/apache/apisix-ingress-controller/api/adc"
)

// TestSerializeUpstreamWithPassiveChecks verifies that a kine Upstream with
// passive health checks serializes to the JSON shape expected by pingsix's
// HealthCheck/PassiveCheck deserialization contract.
func TestSerializeUpstreamWithPassiveChecks(t *testing.T) {
	upstream := &Upstream{
		Metadata: adc.Metadata{ID: "test-upstream"},
		Nodes:    map[string]uint32{"127.0.0.1:8080": 100},
		Checks: &HealthCheck{
			Passive: &PassiveCheck{
				Type: PassiveCheckTypeHTTP,
				Healthy: &PassiveHealthy{
					HTTPStatuses: []uint32{200, 201},
					Successes:    5,
				},
				Unhealthy: &PassiveUnhealthy{
					HTTPStatuses: []uint32{500, 503},
					HTTPFailures: 5,
					TCPFailures:  2,
					Timeouts:     7,
				},
			},
		},
	}

	data, err := json.Marshal(upstream)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	jsonStr := string(data)

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}

	checksRaw, ok := raw["checks"]
	if !ok {
		t.Fatalf("checks key missing in JSON: %s", jsonStr)
	}
	var checks map[string]json.RawMessage
	if err := json.Unmarshal(checksRaw, &checks); err != nil {
		t.Fatalf("unmarshal checks failed: %v", err)
	}
	if _, ok := checks["active"]; ok {
		t.Errorf("checks.active should be absent, got %s", checksRaw)
	}

	passiveRaw, ok := checks["passive"]
	if !ok {
		t.Fatalf("checks.passive key missing in JSON: %s", jsonStr)
	}
	var passive map[string]json.RawMessage
	if err := json.Unmarshal(passiveRaw, &passive); err != nil {
		t.Fatalf("unmarshal checks.passive failed: %v", err)
	}

	// checks.passive.type
	var pType string
	if err := json.Unmarshal(passive["type"], &pType); err != nil || pType != string(PassiveCheckTypeHTTP) {
		t.Errorf("checks.passive.type = %q, want %q", pType, PassiveCheckTypeHTTP)
	}

	// checks.passive.healthy.http_statuses
	healthyRaw, ok := passive["healthy"]
	if !ok {
		t.Fatalf("checks.passive.healthy missing in JSON: %s", jsonStr)
	}
	var healthy map[string]json.RawMessage
	if err := json.Unmarshal(healthyRaw, &healthy); err != nil {
		t.Fatalf("unmarshal checks.passive.healthy failed: %v", err)
	}
	var healthyStatuses []uint32
	if err := json.Unmarshal(healthy["http_statuses"], &healthyStatuses); err != nil {
		t.Fatalf("unmarshal healthy.http_statuses failed: %v", err)
	}
	if len(healthyStatuses) != 2 || healthyStatuses[0] != 200 || healthyStatuses[1] != 201 {
		t.Errorf("checks.passive.healthy.http_statuses = %v, want [200 201]", healthyStatuses)
	}

	// checks.passive.healthy.successes
	var successes uint32
	if err := json.Unmarshal(healthy["successes"], &successes); err != nil || successes != 5 {
		t.Errorf("checks.passive.healthy.successes = %d, want 5", successes)
	}

	// checks.passive.unhealthy.*
	unhealthyRaw, ok := passive["unhealthy"]
	if !ok {
		t.Fatalf("checks.passive.unhealthy missing in JSON: %s", jsonStr)
	}
	var unhealthy map[string]json.RawMessage
	if err := json.Unmarshal(unhealthyRaw, &unhealthy); err != nil {
		t.Fatalf("unmarshal checks.passive.unhealthy failed: %v", err)
	}
	var httpFailures uint32
	if err := json.Unmarshal(unhealthy["http_failures"], &httpFailures); err != nil || httpFailures != 5 {
		t.Errorf("checks.passive.unhealthy.http_failures = %d, want 5", httpFailures)
	}
	var tcpFailures uint32
	if err := json.Unmarshal(unhealthy["tcp_failures"], &tcpFailures); err != nil || tcpFailures != 2 {
		t.Errorf("checks.passive.unhealthy.tcp_failures = %d, want 2", tcpFailures)
	}
	var timeouts uint32
	if err := json.Unmarshal(unhealthy["timeouts"], &timeouts); err != nil || timeouts != 7 {
		t.Errorf("checks.passive.unhealthy.timeouts = %d, want 7", timeouts)
	}
}

// TestSerializePassiveZeroValuesOmitted verifies the omitempty contract: zero
// thresholds and empty http_statuses must be absent from the JSON so that
// pingsix defaults take effect (e.g. successes:0 would otherwise disable
// recovery in pingsix semantics).
func TestSerializePassiveZeroValuesOmitted(t *testing.T) {
	upstream := &Upstream{
		Metadata: adc.Metadata{ID: "test-upstream"},
		Nodes:    map[string]uint32{"127.0.0.1:8080": 100},
		Checks: &HealthCheck{
			Passive: &PassiveCheck{
				Type: PassiveCheckTypeHTTP,
				Healthy: &PassiveHealthy{
					HTTPStatuses: []uint32{200},
				},
				Unhealthy: &PassiveUnhealthy{},
			},
		},
	}

	data, err := json.Marshal(upstream)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	jsonStr := string(data)

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	var checks map[string]json.RawMessage
	if err := json.Unmarshal(raw["checks"], &checks); err != nil {
		t.Fatalf("unmarshal checks failed: %v", err)
	}
	var passive map[string]json.RawMessage
	if err := json.Unmarshal(checks["passive"], &passive); err != nil {
		t.Fatalf("unmarshal checks.passive failed: %v", err)
	}

	var healthy map[string]json.RawMessage
	if err := json.Unmarshal(passive["healthy"], &healthy); err != nil {
		t.Fatalf("unmarshal checks.passive.healthy failed: %v", err)
	}
	if _, ok := healthy["successes"]; ok {
		t.Errorf("healthy.successes should be omitted (zero value), got %s", jsonStr)
	}

	var unhealthy map[string]json.RawMessage
	if err := json.Unmarshal(passive["unhealthy"], &unhealthy); err != nil {
		t.Fatalf("unmarshal checks.passive.unhealthy failed: %v", err)
	}
	for _, key := range []string{"http_statuses", "http_failures", "tcp_failures", "timeouts"} {
		if _, ok := unhealthy[key]; ok {
			t.Errorf("unhealthy.%s should be omitted (zero value), got %s", key, jsonStr)
		}
	}

	// sanity: non-zero values elsewhere still present
	if !strings.Contains(jsonStr, "\"http_statuses\":[200]") {
		t.Errorf("expected healthy.http_statuses [200] present, got %s", jsonStr)
	}
	if _, ok := passive["type"]; !ok {
		t.Errorf("passive.type should be present, got %s", jsonStr)
	}
}

// TestSerializeActiveOnlyNoPassiveKey verifies that a pure active checks config
// does not emit the checks.passive key.
func TestSerializeActiveOnlyNoPassiveKey(t *testing.T) {
	upstream := &Upstream{
		Metadata: adc.Metadata{ID: "test-upstream"},
		Nodes:    map[string]uint32{"127.0.0.1:8080": 100},
		Checks: &HealthCheck{
			Active: &ActiveCheck{
				Type:     ActiveCheckTypeHTTP,
				HTTPPath: "/health",
			},
		},
	}

	data, err := json.Marshal(upstream)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	var checks map[string]json.RawMessage
	if err := json.Unmarshal(raw["checks"], &checks); err != nil {
		t.Fatalf("unmarshal checks failed: %v", err)
	}
	if _, ok := checks["passive"]; ok {
		t.Errorf("checks.passive should be absent for active-only config, got %s", string(data))
	}
	if _, ok := checks["active"]; !ok {
		t.Errorf("checks.active should be present, got %s", string(data))
	}
}

// TestSerializeRouteEnableWebsocket verifies that a kine Route serializes the
// enable_websocket field in the JSON shape expected by pingsix's Route schema
// (serde field `enable_websocket`, default false).
func TestSerializeRouteEnableWebsocket(t *testing.T) {
	route := &Route{
		Metadata:        adc.Metadata{ID: "test-route"},
		URIs:            []string{"/ws"},
		EnableWebsocket: true,
	}

	data, err := json.Marshal(route)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	jsonStr := string(data)
	if !strings.Contains(jsonStr, "\"enable_websocket\":true") {
		t.Errorf("expected \"enable_websocket\":true in JSON, got %s", jsonStr)
	}

	// false is the pingsix default, so the key must be omitted (omitempty)
	route.EnableWebsocket = false
	data, err = json.Marshal(route)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if strings.Contains(string(data), "enable_websocket") {
		t.Errorf("enable_websocket should be omitted when false, got %s", string(data))
	}
}
