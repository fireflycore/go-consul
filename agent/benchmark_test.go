package agent

import (
	"testing"
)

func BenchmarkNewServiceNode(b *testing.B) {
	o := options("auth", 9090)
	for b.Loop() {
		if _, err := NewServiceNode(o); err != nil {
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
