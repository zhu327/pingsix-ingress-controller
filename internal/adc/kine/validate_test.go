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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	adctypes "github.com/apache/apisix-ingress-controller/api/adc"
)

func testCertPEM(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "example.com"},
		DNSNames:     []string{"example.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return string(certPEM), string(keyPEM)
}

func validADCResources(t *testing.T) (*adctypes.Resources, string, string) {
	t.Helper()
	cert, key := testCertPEM(t)
	return &adctypes.Resources{
		Services: []*adctypes.Service{{
			Metadata: adctypes.Metadata{ID: "svc1", Name: "svc1"},
			Hosts:    []string{"example.com"},
			Upstream: &adctypes.Upstream{
				Metadata: adctypes.Metadata{ID: "up1", Name: "up1"},
				Nodes:    adctypes.UpstreamNodes{{Host: "127.0.0.1", Port: 8080, Weight: 1}},
				Type:     adctypes.Roundrobin,
				Scheme:   "http",
			},
			Routes: []*adctypes.Route{{
				Metadata: adctypes.Metadata{ID: "route1", Name: "route1"},
				Uris:     []string{"/api"},
			}},
		}},
		SSLs: []*adctypes.SSL{{
			Metadata:     adctypes.Metadata{ID: "ssl1", Name: "ssl1"},
			Certificates: []adctypes.Certificate{{Certificate: cert, Key: key}},
			Snis:         []string{"example.com"},
		}},
	}, cert, key
}

func issueMessages(verr *PingSIXValidationError) string {
	if verr == nil {
		return ""
	}
	return verr.Error()
}

func TestConvertPingSIXURIs(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"/api", "/api"},
		{"/api/", "/api/"},
		{"/api/*", "/api/{*p}"},
		{"/*", "/{*p}"},
		{"/api/{*p}", "/api/{*p}"},
		{"/api/{id}", "/api/{id}"},
	}
	for _, tt := range tests {
		got, err := convertPingSIXURIs([]string{tt.in})
		if err != nil {
			t.Fatalf("convertPingSIXURIs(%q): %v", tt.in, err)
		}
		if len(got) != 1 || got[0] != tt.want {
			t.Errorf("convertPingSIXURIs(%q) = %v, want [%s]", tt.in, got, tt.want)
		}
	}
	for _, bad := range []string{"", "/api*", "~^/api", "/api/{*p}/tail", "/api/{", "/api/{id"} {
		if _, err := convertPingSIXURIs([]string{bad}); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestTransferRouteRejectsUnsupportedPredicatesAndPriority(t *testing.T) {
	svc := adcServiceFixture()
	base := &adctypes.Route{Metadata: adctypes.Metadata{Name: "r"}, Uris: []string{"/api"}}
	base.Vars = adctypes.Vars{{{StrVal: "http_x_test"}, {StrVal: "=="}, {StrVal: "1"}}}
	if _, err := convertRoute(base, svc); err == nil || !strings.Contains(err.Error(), "vars") {
		t.Fatalf("expected vars rejection, got %v", err)
	}
	base.Vars = nil
	base.RemoteAddrs = []string{"127.0.0.1"}
	if _, err := convertRoute(base, svc); err == nil || !strings.Contains(err.Error(), "remote_addrs") {
		t.Fatalf("expected remote_addrs rejection, got %v", err)
	}
	base.RemoteAddrs = nil
	base.FilterFunc = "function() end"
	if _, err := convertRoute(base, svc); err == nil || !strings.Contains(err.Error(), "filter_func") {
		t.Fatalf("expected filter_func rejection, got %v", err)
	}
	base.FilterFunc = ""
	neg := int64(-1)
	base.Priority = &neg
	if _, err := convertRoute(base, svc); err == nil {
		t.Fatal("expected negative priority rejection")
	}
	high := int64(1 << 40)
	base.Priority = &high
	if _, err := convertRoute(base, svc); err == nil {
		t.Fatal("expected out-of-range priority rejection")
	}
}

func adcServiceFixture() *adctypes.Service {
	return &adctypes.Service{
		Metadata: adctypes.Metadata{ID: "svc1", Name: "svc1"},
		Upstream: &adctypes.Upstream{
			Nodes: adctypes.UpstreamNodes{{Host: "127.0.0.1", Port: 8080, Weight: 1}},
		},
	}
}

func TestUpstreamNodePriorityIPv6AndTLS(t *testing.T) {
	svc := &adctypes.Service{Metadata: adctypes.Metadata{Name: "svc"}}
	up, err := convertUpstream(&adctypes.Upstream{
		Metadata: adctypes.Metadata{ID: "up", Name: "up"},
		Nodes: adctypes.UpstreamNodes{
			{Host: "::1", Port: 8080, Weight: 2, Priority: 5},
			{Host: "10.0.0.1", Port: 80, Weight: 1, Priority: -1},
		},
		Type: adctypes.Roundrobin,
		TLS:  &adctypes.ClientTLS{Cert: "c", Key: "k"},
	}, svc)
	if err != nil {
		t.Fatalf("convertUpstream: %v", err)
	}
	if up.TLS == nil || up.TLS.ClientCert != "c" || up.TLS.ClientKey != "k" {
		t.Fatalf("TLS not converted: %+v", up.TLS)
	}
	if up.Nodes["[::1]:8080"] != 2 || up.NodePriority["[::1]:8080"] != 5 {
		t.Fatalf("IPv6 node/priority lost: nodes=%v priorities=%v", up.Nodes, up.NodePriority)
	}
	raw, err := json.Marshal(up)
	if err != nil {
		t.Fatalf("marshal upstream: %v", err)
	}
	var decoded struct {
		Nodes []struct {
			Host     string `json:"host"`
			Port     int    `json:"port"`
			Weight   uint32 `json:"weight"`
			Priority int8   `json:"priority"`
		} `json:"nodes"`
		TLS *UpstreamTLS `json:"tls"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal upstream: %v", err)
	}
	if len(decoded.Nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %s", raw)
	}
	foundV6 := false
	for _, n := range decoded.Nodes {
		if n.Host == "::1" && n.Port == 8080 && n.Weight == 2 && n.Priority == 5 {
			foundV6 = true
		}
	}
	if !foundV6 {
		t.Fatalf("IPv6 node not emitted in list form: %s", raw)
	}
	if decoded.TLS == nil || decoded.TLS.ClientCert != "c" {
		t.Fatalf("tls not emitted: %s", raw)
	}
}

func TestUpstreamJSONRoundTrip(t *testing.T) {
	original := &Upstream{
		Metadata:     adctypes.Metadata{ID: "up1", Name: "up1"},
		Nodes:        Nodes{"[::1]:8080": 2, "10.0.0.1:80": 1},
		NodePriority: map[string]int8{"[::1]:8080": 5, "10.0.0.1:80": -1},
		Type:         SelectionTypeRoundRobin,
		Scheme:       UpstreamSchemeHTTPS,
		TLS:          &UpstreamTLS{ClientCert: "cert", ClientKey: "key"},
	}
	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded Upstream
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.ID != "up1" || decoded.Nodes["[::1]:8080"] != 2 || decoded.Nodes["10.0.0.1:80"] != 1 {
		t.Fatalf("nodes lost in round trip: %+v (%s)", decoded.Nodes, raw)
	}
	if decoded.NodePriority["[::1]:8080"] != 5 || decoded.NodePriority["10.0.0.1:80"] != -1 {
		t.Fatalf("node priorities lost in round trip: %+v", decoded.NodePriority)
	}
	if decoded.TLS == nil || decoded.TLS.ClientCert != "cert" || decoded.TLS.ClientKey != "key" {
		t.Fatalf("tls lost in round trip: %+v", decoded.TLS)
	}
	// Re-marshaling the decoded value must be byte-identical.
	raw2, err := json.Marshal(&decoded)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	if string(raw) != string(raw2) {
		t.Fatalf("round trip not stable:\n%s\n%s", raw, raw2)
	}
}

func TestValidateResourcesForPingSIXBaseValid(t *testing.T) {
	res, _, _ := validADCResources(t)
	if err := ValidateResourcesForPingSIX(res); err != nil {
		t.Fatalf("valid resources rejected: %v", err)
	}
}

func TestValidateResourcesForPingSIXFailClosed(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*adctypes.Resources)
		substr string
	}{
		{
			name: "route vars",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Routes[0].Vars = adctypes.Vars{{{StrVal: "http_x"}, {StrVal: "=="}, {StrVal: "1"}}}
			},
			substr: "vars",
		},
		{
			name: "route remote addrs",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Routes[0].RemoteAddrs = []string{"10.0.0.1"}
			},
			substr: "remote_addrs",
		},
		{
			name: "route regex uri",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Routes[0].Uris = []string{"~^/api"}
			},
			substr: "regex",
		},
		{
			name: "route wildcard conversion conflict",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Routes = append(r.Services[0].Routes, &adctypes.Route{
					Metadata: adctypes.Metadata{ID: "route2", Name: "route2"},
					Uris:     []string{"/api/*"},
					Hosts:    []string{"example.com"},
				})
				r.Services[0].Routes[0].Uris = []string{"/api/{id}"}
				r.Services[0].Routes[0].Hosts = []string{"example.com"}
			},
			substr: "conflicts",
		},
		{
			name: "route conflict across exact and wildcard host groups",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Routes[0].Uris = []string{"/api/*"}
				r.Services[0].Routes[0].Hosts = []string{"foo.example.com"}
				r.Services[0].Routes = append(r.Services[0].Routes, &adctypes.Route{
					Metadata: adctypes.Metadata{ID: "route2", Name: "route2"},
					Uris:     []string{"/api/{id}"},
					Hosts:    []string{"*.example.com"},
				})
			},
			substr: "conflicts",
		},
		{
			name: "upstream least_conn",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Upstream.Type = adctypes.LeastConn
			},
			substr: "load balancer type",
		},
		{
			name: "upstream unsupported hash_on",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Upstream.HashOn = "consumer"
			},
			substr: "hash_on",
		},
		{
			name: "upstream discovery",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Upstream.ServiceName = "svc"
				r.Services[0].Upstream.DiscoveryType = "kubernetes"
			},
			substr: "discovery",
		},
		{
			name: "upstream empty nodes",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Upstream.Nodes = nil
			},
			substr: "nodes cannot be empty",
		},
		{
			name: "upstream all disabled nodes",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Upstream.Nodes = adctypes.UpstreamNodes{{Host: "127.0.0.1", Port: 80, Weight: 0}}
			},
			substr: "no enabled nodes",
		},
		{
			name: "upstream timeout out of range",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Upstream.Timeout = &adctypes.Timeout{Connect: 100000, Send: 1, Read: 1}
			},
			substr: "outside pingsix range",
		},
		{
			name: "upstream partial timeout",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Upstream.Timeout = &adctypes.Timeout{Connect: 5}
			},
			substr: "must be > 0",
		},
		{
			name: "unsupported plugin",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Plugins = adctypes.Plugins{"forward-auth": map[string]any{"uri": "http://auth"}}
			},
			substr: "not supported by pingsix",
		},
		{
			name: "basic auth without inline credentials",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Plugins = adctypes.Plugins{"basic-auth": map[string]any{}}
			},
			substr: "requires inline username and password",
		},
		{
			name: "key auth without inline credentials",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Plugins = adctypes.Plugins{"key-auth": map[string]any{"header": "X-Key"}}
			},
			substr: "requires inline key or keys",
		},
		{
			name: "consumer unsupported",
			mutate: func(r *adctypes.Resources) {
				r.Consumers = []*adctypes.Consumer{{Metadata: adctypes.Metadata{Name: "c"}, Username: "c"}}
			},
			substr: "consumers are not supported",
		},
		{
			name: "plugin metadata unsupported",
			mutate: func(r *adctypes.Resources) {
				r.PluginMetadata = adctypes.PluginMetadata{"http-logger": map[string]any{}}
			},
			substr: "plugin_metadata",
		},
		{
			name: "stream route unsupported",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].StreamRoutes = []*adctypes.StreamRoute{{Metadata: adctypes.Metadata{ID: "sr"}}}
			},
			substr: "stream routes",
		},
		{
			name: "ssl downstream mtls",
			mutate: func(r *adctypes.Resources) {
				r.SSLs[0].Client = &adctypes.ClientClass{CA: "ca"}
			},
			substr: "mTLS",
		},
		{
			name: "ssl ssl_protocols",
			mutate: func(r *adctypes.Resources) {
				r.SSLs[0].SSLProtocols = []adctypes.SSLProtocol{adctypes.TLSv12}
			},
			substr: "ssl_protocols",
		},
		{
			name: "ssl duplicate snis",
			mutate: func(r *adctypes.Resources) {
				extra := *r.SSLs[0]
				extra.ID = "ssl2"
				extra.Name = "ssl2"
				r.SSLs = append(r.SSLs, &extra)
			},
			substr: "duplicate SNI",
		},
		{
			name: "ssl invalid pem",
			mutate: func(r *adctypes.Resources) {
				r.SSLs[0].Certificates[0].Certificate = "not a cert"
			},
			substr: "not valid PEM",
		},
		{
			name: "upstream duplicate node address",
			mutate: func(r *adctypes.Resources) {
				r.Services[0].Upstream.Nodes = adctypes.UpstreamNodes{
					{Host: "127.0.0.1", Port: 8080, Weight: 1},
					{Host: "127.0.0.1", Port: 8080, Weight: 0},
				}
			},
			substr: "duplicate node address",
		},
		{
			name: "duplicate service id",
			mutate: func(r *adctypes.Resources) {
				r.Services = append(r.Services, &adctypes.Service{
					Metadata: adctypes.Metadata{ID: "svc1", Name: "svc1-dup"},
					Upstream: &adctypes.Upstream{Nodes: adctypes.UpstreamNodes{{Host: "127.0.0.1", Port: 80, Weight: 1}}},
				})
			},
			substr: "duplicate resource id",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, _, _ := validADCResources(t)
			tt.mutate(res)
			verr := ValidateResourcesForPingSIX(res)
			if verr == nil {
				t.Fatalf("expected validation error containing %q", tt.substr)
			}
			if !strings.Contains(issueMessages(verr), tt.substr) {
				t.Fatalf("error %q does not contain %q", verr.Error(), tt.substr)
			}
		})
	}
}

func TestValidateResourcesForPingSIXValidAuthPlugins(t *testing.T) {
	res, _, _ := validADCResources(t)
	res.Services[0].Plugins = adctypes.Plugins{
		"basic-auth": &adctypes.BasicAuthConfig{Username: "u", Password: "p"},
		"key-auth":   &adctypes.KeyAuthConfig{Key: "k"},
		"jwt-auth":   map[string]any{"secret": "s"},
		"csrf":       map[string]any{"key": "c"},
	}
	if err := ValidateResourcesForPingSIX(res); err != nil {
		t.Fatalf("valid auth plugins rejected: %v", err)
	}
}

func TestTransferResourcesRejectsUnsupportedResourceKinds(t *testing.T) {
	if _, err := TransferResources(&adctypes.Resources{
		Consumers: []*adctypes.Consumer{{Username: "c"}},
	}); err == nil {
		t.Fatal("expected consumers rejection")
	}
	if _, err := TransferResources(&adctypes.Resources{
		PluginMetadata: adctypes.PluginMetadata{"http-logger": map[string]any{}},
	}); err == nil {
		t.Fatal("expected plugin_metadata rejection")
	}
	if _, err := TransferResources(&adctypes.Resources{
		Services: []*adctypes.Service{{
			Metadata:     adctypes.Metadata{Name: "s"},
			Upstream:     &adctypes.Upstream{Nodes: adctypes.UpstreamNodes{{Host: "127.0.0.1", Port: 80, Weight: 1}}},
			StreamRoutes: []*adctypes.StreamRoute{{Metadata: adctypes.Metadata{ID: "sr"}}},
		}},
	}); err == nil {
		t.Fatal("expected stream routes rejection")
	}
}
