package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	wire "github.com/fireflycore/go-control-contract/agent"
	"github.com/fireflycore/go-micro/app"
	"github.com/fireflycore/go-micro/kernel"
	"github.com/fireflycore/go-micro/service"
)

var hello = Handshake{
	AgentId: "a:z:127.0.0.1",
	Session: wire.Session{
		AgentRunId: "run",
		SessionId:  "private-session",
	},
}

func connectedEvent() ConnectionEvent {
	return ConnectionEvent{
		Type:      "connected",
		Connected: true,
		Handshake: hello,
	}
}

func options(name string, port uint) *ServiceOptions {
	return &ServiceOptions{
		App: app.Config{
			Id:         "app-1",
			InstanceId: "app-1-1",
			Name:       name,
			Env:        "prod",
			Version:    "1.0.0",
			Secret:     "sensitive",
		},
		Kernel: kernel.Config{
			Language: "go",
			Version:  "1.25.1",
		},
		Service: service.Config{
			Name:          name,
			Namespace:     "default",
			Type:          "svc",
			ClusterDomain: "cluster.local",
			Port:          9090,
			Weight:        100,
		},
		Protocol:   "grpc",
		ServerPort: port,
	}
}

func testServiceNode(name string, port uint) *ServiceNode {
	o := options(name, port)
	svc := registrationService(o.Service)
	return &ServiceNode{
		App: wire.Application{
			Id:         o.App.Id,
			InstanceId: o.App.InstanceId,
			Name:       name,
			Env:        o.App.Env,
			Version:    o.App.Version,
		},
		Kernel: wire.Kernel{
			Language: o.Kernel.Language,
			Version:  o.Kernel.Version,
		},
		Service:          svc,
		DNS:              svc.DNS(),
		Protocol:         o.Protocol,
		ServerPort:       port,
		CapabilityDigest: strings.Repeat("a", 64),
	}
}

func serving(h Handshake, n ServiceNode) Receipt {
	return Receipt{
		AgentId:        h.AgentId,
		AgentRunId:     h.AgentRunId,
		SlotGeneration: 7,
		State:          wire.StateServing,
		LeaseStatus:    wire.LeaseConfirmed,
		Node:           n,
	}
}

type fakeClient struct {
	registerCalls   []ServiceNode
	drainCalls      []DrainRequest
	deregisterCalls []DeregisterRequest
	queries         int
	current         Receipt
	regErr          error
	drainErr        error
	deregisterErr   error
}

func (f *fakeClient) Register(_ context.Context, h Handshake, n ServiceNode) (Receipt, error) {
	f.registerCalls = append(f.registerCalls, n)
	if f.regErr != nil {
		return Receipt{}, f.regErr
	}
	f.current = serving(h, n)
	return f.current, nil
}

func (f *fakeClient) Ownership(context.Context, Handshake, NodeKey) (Receipt, error) {
	f.queries++
	if f.current.SlotGeneration == 0 {
		return Receipt{}, &SidecarAPIError{
			StatusCode: 404,
			Code:       "service_not_found",
		}
	}
	return f.current, nil
}

func (f *fakeClient) Drain(_ context.Context, _ Handshake, d DrainRequest) (Receipt, error) {
	f.drainCalls = append(f.drainCalls, d)
	f.current.State = wire.StateDraining
	f.current.LeaseStatus = wire.LeaseStopped
	f.current.OfflineAction = wire.DrainAction
	f.current.RemoteConfirmed = f.drainErr == nil
	return f.current, f.drainErr
}

func (f *fakeClient) Deregister(_ context.Context, _ Handshake, d DeregisterRequest) (Receipt, error) {
	f.deregisterCalls = append(f.deregisterCalls, d)
	if f.deregisterErr != nil {
		return Receipt{}, f.deregisterErr
	}
	f.current.State = wire.StateDeregistered
	f.current.LeaseStatus = wire.LeaseStopped
	f.current.OfflineAction = wire.DeregisterAction
	f.current.RemoteConfirmed = true
	return f.current, f.deregisterErr
}

func registered(t *testing.T, c *Controller) {
	t.Helper()
	if err := c.OnConnected(t.Context(), hello); err != nil {
		t.Fatal(err)
	}
}

func TestControllerOnConnectedReplaysRegister(t *testing.T) {
	f := &fakeClient{regErr: errors.New("temporary")}
	node := testServiceNode("auth", 9090)
	c, _ := NewController(f, node)
	if err := c.Register(t.Context()); !errors.Is(err, ErrNoSession) {
		t.Fatal(err)
	}
	if c.OnConnected(t.Context(), hello) == nil {
		t.Fatal("accepted failure")
	}
	node.App.Name = "changed"
	f.regErr = nil
	registered(t, c)
	registered(t, c)
	s := c.Status()
	if s.LastError != "" || s.RegisterReplayCount != 2 || s.RegisterReplayFailureCount != 1 || !s.Connected || !s.Registered || f.queries != 1 || len(f.registerCalls) != 3 || f.current.Node.App.Name != "auth" {
		t.Fatal(s)
	}
	c.OnDisconnected()
	if !errors.Is(c.Register(t.Context()), ErrNoSession) {
		t.Fatal("reused expired session")
	}
}

func TestControllerDrainAndDeregisterUseServiceNode(t *testing.T) {
	f := &fakeClient{}
	c, _ := NewController(f, testServiceNode("payment", 8080))
	registered(t, c)
	if err := c.Drain(t.Context(), "20s"); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(c.OnConnected(t.Context(), hello), ErrStopping) {
		t.Fatal("revived")
	}
	if err := c.Deregister(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(f.drainCalls) != 1 || f.drainCalls[0].SlotGeneration != 7 || f.drainCalls[0].AppId != "app-1" || len(f.deregisterCalls) != 1 || f.deregisterCalls[0].AppInstanceId != "app-1-1" || f.deregisterCalls[0].SlotGeneration != 7 || !c.Status().RemoteConfirmed {
		t.Fatal(c.Status())
	}
}

func TestOfflineRefusesChangedOwner(t *testing.T) {
	for _, change := range []func(*Receipt){
		func(s *Receipt) { s.SlotGeneration++ },
		func(s *Receipt) { s.AgentRunId = "later" },
		func(s *Receipt) { s.AgentId = "other" },
		func(s *Receipt) { s.Node.App.InstanceId = "new" },
		func(s *Receipt) { s.Node.CapabilityDigest = strings.Repeat("b", 64) },
		func(s *Receipt) { s.Node.RunDate = "later" },
	} {
		f := &fakeClient{}
		c, _ := NewController(f, testServiceNode("auth", 8080))
		registered(t, c)
		change(&f.current)
		if !errors.Is(c.Drain(t.Context(), "20s"), ErrOwnershipChanged) || len(f.drainCalls) != 0 {
			t.Fatal(c.Status())
		}
	}
}

type lostDeregister struct{ fakeClient }

func (f *lostDeregister) Deregister(ctx context.Context, h Handshake, d DeregisterRequest) (Receipt, error) {
	_, _ = f.fakeClient.Deregister(ctx, h, d)
	return Receipt{}, context.DeadlineExceeded
}

func TestLostDeregisterResponseConfirmedByOwnership(t *testing.T) {
	f := &lostDeregister{}
	c, _ := NewController(f, testServiceNode("auth", 9090))
	registered(t, c)
	if err := c.Deregister(t.Context()); err != nil || !c.Status().RemoteConfirmed || len(f.deregisterCalls) != 1 || f.queries != 2 {
		t.Fatal(err, c.Status())
	}
}

func TestRejectionDoesNotGrantCleanupRights(t *testing.T) {
	for _, code := range []string{"identity_conflict", "service_inactive", "stale_generation", "invalid_service_node"} {
		f := &fakeClient{
			regErr: &SidecarAPIError{
				StatusCode: 409,
				Code:       code,
			},
		}
		node := testServiceNode("auth", 9090)
		c, _ := NewController(f, node)
		if err := c.OnConnected(t.Context(), hello); !apiCode(err, code) {
			t.Fatal(err)
		}
		f.current = serving(hello, *node)
		if err := c.OnConnected(t.Context(), hello); !errors.Is(err, ErrStopping) {
			t.Fatal(err)
		}
		if err := c.Deregister(t.Context()); err != nil || len(f.deregisterCalls) != 0 || f.queries != 0 {
			t.Fatal(err)
		}
	}
}

type pendingClient struct {
	fakeClient
	pending int
}

func (f *pendingClient) Ownership(ctx context.Context, h Handshake, key NodeKey) (Receipt, error) {
	if f.pending > 0 {
		f.pending--
		return Receipt{}, &SidecarAPIError{
			StatusCode: 202,
			Code:       "registration_pending",
		}
	}
	return f.fakeClient.Ownership(ctx, h, key)
}

func TestPendingRegistrationRequiresQuery(t *testing.T) {
	for _, state := range []wire.ServiceState{
		wire.StateRegistering,
		wire.StateRegistered,
		wire.StateServing,
		wire.StateIsolated,
		wire.StateDraining,
	} {
		t.Run(string(state), func(t *testing.T) {
			f := &pendingClient{pending: 1}
			f.regErr = context.DeadlineExceeded
			node := testServiceNode("auth", 9090)
			c, _ := NewController(f, node)
			if err := c.OnConnected(t.Context(), hello); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
			if err := c.Register(t.Context()); !apiCode(err, "registration_pending") || len(f.registerCalls) != 1 || c.Status().SlotGeneration != 0 {
				t.Fatal(err, c.Status())
			}
			f.current = serving(hello, *node)
			f.current.State = state
			f.regErr = nil
			count := 1
			switch state {
			case wire.StateRegistering, wire.StateRegistered:
				f.current.LeaseStatus = wire.LeasePending
				count++
			case wire.StateIsolated:
				f.current.LeaseStatus = wire.LeaseStopped
			case wire.StateDraining:
				f.current.LeaseStatus = wire.LeaseStopped
				f.current.OfflineAction = wire.DrainAction
			}
			err := c.Register(t.Context())
			s := c.Status()
			if state == wire.StateDraining {
				if !errors.Is(err, ErrStopping) || !s.Stopping || s.Registered {
					t.Fatal(err, s)
				}
			} else if err != nil || !s.Registered || s.SlotGeneration != 7 || state == wire.StateIsolated && s.State != state {
				t.Fatal(err, s)
			}
			if len(f.registerCalls) != count {
				t.Fatal("unexpected write count")
			}
		})
	}
}
