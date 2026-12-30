package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fireflycore/go-control-contract/manifest"
	"github.com/fireflycore/go-control-contract/routing"
	"google.golang.org/grpc"
	health "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
)

func init() {
	const path = grpc_reflection_v1.ServerReflection_ServerReflectionInfo_FullMethodName
	manifest.Register(manifest.Method{RPC: routing.RPC{Path: path, Signature: routing.Digest(nil)}, ClientStream: true, ServerStream: true, HTTP: []routing.HTTPRoute{{FullMethod: path, Verb: "POST", Path: "/test"}}})
}

func TestRegistrationFromServer(t *testing.T) {
	o := options("auth", 9090)
	enabled := true
	o.HealthCheck.Enabled = &enabled
	cfg := SidecarAgentConfig{}
	a, err := New(o, cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	health.RegisterHealthServer(srv, nil)
	if err = a.RegisterGRPC(srv.GetServiceInfo()); err != nil || len(a.Node.Methods) != 0 {
		t.Fatal("health became a business method")
	}
	grpc_reflection_v1.RegisterServerReflectionServer(srv, nil)
	if err = a.RegisterGRPC(srv.GetServiceInfo()); err != nil {
		t.Fatal(err)
	}
	enabled = false
	if !*a.Node.HealthCheck.Enabled || len(a.Node.Methods) != 1 || a.Node.Methods[0].Path != grpc_reflection_v1.ServerReflection_ServerReflectionInfo_FullMethodName {
		t.Fatal(a.Node)
	}
	raw, _ := json.Marshal(a.Node)
	for _, bad := range []string{"secret", "sensitive", "descriptor_ref"} {
		if strings.Contains(string(raw), bad) {
			t.Fatal(bad)
		}
	}
	if len(a.Node.HTTPRoutes) != 1 || a.Node.HTTPRoutes[0].Path != "/test" {
		t.Fatal(a.Node.HTTPRoutes)
	}
	a.Node.HTTPRoutes[0].Path = "/changed"
	if a.Controller.node.HTTPRoutes[0].Path != "/test" {
		t.Fatal("mutable HTTP mapping escaped")
	}
	if err := a.RegisterGRPC(map[string]grpc.ServiceInfo{"Missing": {Methods: []grpc.MethodInfo{{Name: "Method"}}}}); err == nil || !strings.Contains(err.Error(), "buf generate") {
		t.Fatal(err)
	}
	a.Node.Methods[0].Path = "changed"
	a.Node.BindingDigest = "changed"
	*a.Node.HealthCheck.Enabled = false
	if !*a.Controller.node.HealthCheck.Enabled || a.Controller.node.Methods[0].Path == "changed" || a.Status().BindingDigest != a.Controller.node.Binding().Digest() {
		t.Fatal("mutable registration escaped")
	}
	if cfg.BaseURL != "" || cfg.GracePeriod != "" || a.Source.watchURL != DefaultAdminBaseURL+"/watch" {
		t.Fatal("invalid defaults")
	}
	info := srv.GetServiceInfo()
	for _, svc := range info {
		for i := range svc.Methods {
			svc.Methods[i].IsClientStream = false
		}
	}
	if err = a.RegisterGRPC(info); err == nil {
		t.Fatal("stream mismatch accepted")
	}
	if _, err = NewServiceNode(nil); err == nil {
		t.Fatal("nil options accepted")
	}
}
