package agent

import (
	"testing"

	"github.com/fireflycore/go-control-contract/routing"
)

func BenchmarkParseCapability(b *testing.B) {
	c := capability(options("orders", 9999))
	c.EndpointOnly = false
	c.Methods = []routing.Method{{FullMethod: "/shop.v1.Order/Read"}}
	raw, _ := c.BuildCapability().Marshal()
	for b.Loop() {
		if _, err := routing.ParseBuildCapability(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNewServiceNode(b *testing.B) {
	o := options("auth", 9090)
	cfg := candidate(b, capability(o))
	for b.Loop() {
		if _, _, err := NewServiceNode(o, cfg.CapabilityPath, cfg.CapabilityDigest); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkControllerOnConnected(b *testing.B) {
	f := &fakeClient{}
	c, _ := NewController(f, testServiceNode("auth", 9090))
	for b.Loop() {
		f.registerCalls = f.registerCalls[:0]
		if err := c.OnConnected(b.Context(), hello); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEmitWatchEvent(b *testing.B) {
	ch := make(chan ConnectionEvent, 1)
	for b.Loop() {
		if err := emitWatchEvent(b.Context(), ch, "connected", "1", []string{connectedJSON}); err != nil {
			b.Fatal(err)
		}
		<-ch
	}
}
