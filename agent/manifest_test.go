package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fireflycore/go-control-contract/routing"
)

func capability(o *ServiceOptions) routing.Capability {
	return routing.Capability{
		Version:      routing.Version,
		Binding:      registrationService(o.Service).Binding(o.App.Id, o.Protocol),
		EndpointOnly: true,
		Methods:      []routing.Method{},
		HTTPRoutes:   []routing.HTTPRoute{},
	}
}

func candidate(t testing.TB, cap routing.Capability) SidecarAgentConfig {
	t.Helper()
	published, err := cap.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	b, err := cap.BuildCapability().Marshal()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "capability.json")
	if err = os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	return SidecarAgentConfig{
		CapabilityPath:   p,
		CapabilityDigest: routing.Digest(published),
	}
}

func TestNewBuildsServiceNodeAndNormalizesDefaults(t *testing.T) {
	o := options("auth", 9090)
	enabled := true
	o.HealthCheck.Enabled = &enabled
	cap := capability(o)
	cap.EndpointOnly = false
	cap.Methods = []routing.Method{
		{FullMethod: "/auth.v1.A/Login"},
		{FullMethod: "/auth.v1.A/Logout"},
	}
	cap.HTTPRoutes = []routing.HTTPRoute{
		{
			Verb:       "POST",
			Path:       "/login",
			FullMethod: cap.Methods[0].FullMethod,
		},
	}
	cfg := candidate(t, cap)
	a, err := New(o, cfg)
	if err != nil {
		t.Fatal(err)
	}
	methods := a.BusinessMethods()
	if len(methods) != 2 {
		t.Fatal(methods)
	}
	methods[0] = "changed"
	if err := os.Remove(cfg.CapabilityPath); err != nil {
		t.Fatal(err)
	}
	if got := a.BusinessMethods(); got[0] != "/auth.v1.A/Login" {
		t.Fatal(got)
	}
	enabled = false
	if a.Client.client.baseURL != "http://127.0.0.1:18600" || a.Source.watchURL != DefaultAdminBaseURL+"/watch" || a.Node.CapabilityDigest != cfg.CapabilityDigest || !*a.Node.HealthCheck.Enabled || o.App.Secret != "sensitive" {
		t.Fatal(a.Node)
	}
	raw, _ := json.Marshal(a.Node)
	for _, bad := range []string{"secret", "sensitive", "methods", "Login", "http_routes", "proto_count", "descriptor_ref"} {
		if strings.Contains(string(raw), bad) {
			t.Fatal(bad)
		}
	}
	*a.Node.HealthCheck.Enabled = false
	if !*a.Controller.node.HealthCheck.Enabled {
		t.Fatal("mutable probe escaped")
	}
	// 对外公开的调试节点可被调用方修改，状态仍应来自实际登记的节点。
	a.Node.CapabilityDigest = "changed"
	status := a.Status()
	if status.BaseURL != a.Client.client.baseURL || status.CapabilityDigest != cfg.CapabilityDigest || status.GracePeriod != "20s" {
		t.Fatalf("首次登记前的状态与生效配置不符 %+v", status)
	}
	if cfg.BaseURL != "" || cfg.WatchURL != "" || cfg.GracePeriod != "" {
		t.Fatal("默认值被写回了调用方的配置")
	}
}

func TestCapabilityRejectsMissingChangedOrInvalidInput(t *testing.T) {
	o := options("auth", 9090)
	cfg := candidate(t, capability(o))
	if _, err := New(o, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cfg.CapabilityPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", strings.Repeat("0", 64), "wrong", routing.Digest(data)} {
		x := cfg
		x.CapabilityDigest = bad
		if _, err := New(o, x); err == nil {
			t.Fatal("invalid digest accepted")
		}
	}
	for _, alter := range []func(*ServiceOptions){
		func(o *ServiceOptions) { o.Service.Name = "changed" },
		func(o *ServiceOptions) { o.App.Id = "other" },
		func(o *ServiceOptions) { o.Protocol = "http" },
		func(o *ServiceOptions) { o.Service.Port++ },
		func(o *ServiceOptions) { o.Service.Type = "other" },
		func(o *ServiceOptions) { o.Service.Port = 0 },
		func(o *ServiceOptions) { o.ServerPort = 65536 },
		func(o *ServiceOptions) { o.Service.Weight = 0 },
		func(o *ServiceOptions) { o.HealthCheck.Mode = "bad" },
	} {
		x := *o
		alter(&x)
		if _, err := New(&x, cfg); err == nil {
			t.Fatal("invalid node accepted")
		}
	}
	for _, bad := range []string{
		string(data) + "\n",
		strings.Replace(string(data), "true", "false", 1),
		strings.Replace(string(data), "[]", "null", 1),
		strings.Replace(string(data), "{", `{"old":true,`, 1),
		`{"schema":"firefly.gateway.manifest.v1"}`,
		strings.Repeat("a", 1<<20+1),
	} {
		if err := os.WriteFile(cfg.CapabilityPath, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := New(o, cfg); err == nil {
			t.Fatal("invalid bytes accepted")
		}
	}
	cfg.CapabilityPath = filepath.Join(t.TempDir(), "missing")
	if _, err := New(o, cfg); err == nil {
		t.Fatal("missing file accepted")
	}
	if _, err := New(nil, cfg); err == nil {
		t.Fatal("nil options accepted")
	}
}

func TestHTTPAndGRPCOnlyCapabilities(t *testing.T) {
	for _, protocol := range []string{"grpc", "http"} {
		o := options("auth", 9090)
		o.Protocol = protocol
		cap := capability(o)
		cap.EndpointOnly = false
		if protocol == "grpc" {
			cap.Methods = []routing.Method{{FullMethod: "/auth.A/Get"}}
		} else {
			cap.HTTPRoutes = []routing.HTTPRoute{
				{
					Verb: "GET",
					Path: "/healthz",
				},
			}
		}
		if _, err := New(o, candidate(t, cap)); err != nil {
			t.Fatal(err)
		}
	}
}
