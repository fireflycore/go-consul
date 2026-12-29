package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"
)

type retryClient struct {
	fakeClient
	failure  error
	attempts chan ServiceNode
}

func (c *retryClient) Register(_ context.Context, h Handshake, node ServiceNode) (Receipt, error) {
	c.registerCalls = append(c.registerCalls, node)
	c.attempts <- node
	if len(c.registerCalls) == 1 {
		return Receipt{}, c.failure
	}
	return serving(h, node), nil
}

// 登记暂时失败后，不依赖新的 connected 或 heartbeat 事件也能取得成功回执。
func TestRunnerRetriesRegistrationWithoutReconnect(t *testing.T) {
	client := &retryClient{
		failure: &SidecarAPIError{
			StatusCode: http.StatusServiceUnavailable,
		},
		attempts: make(chan ServiceNode, 4),
	}
	controller, err := NewController(client, testServiceNode("auth", 9090))
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan ConnectionEvent, 1)
	events <- connectedEvent()
	runner, _ := NewRunner(&fakeEventSource{events: events}, controller, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	var nodes []ServiceNode
	for len(nodes) < 2 {
		select {
		case node := <-client.attempts:
			nodes = append(nodes, node)
		case <-time.After(3 * time.Second):
			t.Fatal("registration was not retried")
		}
	}
	// 等待成功状态落地，避免在 client 回包之前读取状态。
	deadline := time.Now().Add(time.Second)
	for !controller.Status().Registered && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	status := controller.Status()
	cancel()
	<-done
	if !nodes[0].Equal(nodes[1]) || !status.Registered || !status.Connected || status.DisconnectCount != 0 || status.RegisterReplayFailureCount != 1 || status.LastError != "" {
		t.Fatalf("unexpected recovery: nodes=%v status=%+v", nodes, status)
	}
}

func waitRegistered(t *testing.T, c *Controller) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !c.Status().Registered {
		if time.Now().After(deadline) {
			t.Fatal("registration timeout", c.Status())
		}
		time.Sleep(time.Millisecond)
	}
}

// 服务端已接管且响应丢失，核对归属后无需再次写入。
func TestRunnerRecoversAfterCommittedRequestTimesOut(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var state Receipt
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n ServiceNode
		if err := json.NewDecoder(r.Body).Decode(&n); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		if len(paths) == 1 {
			state = serving(hello, n)
			mu.Unlock()
			<-r.Context().Done()
			return
		}
		defer mu.Unlock()
		w.Write(envelope("ownership", true, &state))
	}))
	defer server.Close()
	c, _ := NewController(NewApiClient(NewHttpClient(server.URL, 100*time.Millisecond)), testServiceNode("auth", 9090))
	runner, _ := NewRunner(&fakeEventSource{events: readyEvents()}, c, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	waitRegistered(t, c)
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(paths, []string{"/register", "/ownership"}) || c.Status().RegisterReplayFailureCount != 1 || c.Status().LastError != "" {
		t.Fatal(paths, c.Status())
	}
}

// 明确拒绝的登记必须终止，不能在后续重连重新发起。
func TestRunnerDoesNotRetryRejectedRegistration(t *testing.T) {
	client := &retryClient{
		failure: &SidecarAPIError{
			StatusCode: http.StatusConflict,
			Code:       "identity_conflict",
		},
		attempts: make(chan ServiceNode, 4),
	}
	controller, _ := NewController(client, testServiceNode("auth", 9090))
	events := make(chan ConnectionEvent, 1)
	events <- connectedEvent()
	runner, _ := NewRunner(&fakeEventSource{events: events}, controller, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	<-client.attempts
	select {
	case <-client.attempts:
		t.Fatal("rejected registration was retried")
	case err := <-done:
		if !apiCode(err, "identity_conflict") || !controller.Status().Stopping {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("rejection did not stop runner")
	}
}

func TestHeartbeatDoesNotChangeConnectionTimes(t *testing.T) {
	controller, _ := NewController(&fakeClient{}, testServiceNode("auth", 9090))
	if err := controller.OnConnected(context.Background(), hello); err != nil {
		t.Fatal(err)
	}
	before := controller.Status()
	controller.ObserveEvent(ConnectionEvent{Type: ConnectionEventTypeHeartbeat})
	after := controller.Status()
	if after.LastDisconnectedAt != "" || after.LastConnectedAt != before.LastConnectedAt || !after.Connected {
		t.Fatalf("heartbeat changed connection state: %+v", after)
	}
}

type cancelRegisterClient struct {
	fakeClient
	entered       chan struct{}
	returned      chan struct{}
	order         []string
	drainErr      error
	deregisterErr error
}

func (c *cancelRegisterClient) Register(ctx context.Context, h Handshake, n ServiceNode) (Receipt, error) {
	c.current = serving(h, n)
	if c.entered == nil {
		return c.current, nil
	}
	close(c.entered)
	<-ctx.Done()
	c.order = append(c.order, "register canceled")
	close(c.returned)
	return Receipt{}, ctx.Err()
}

func (c *cancelRegisterClient) Drain(context.Context, Handshake, DrainRequest) (Receipt, error) {
	c.order = append(c.order, "drain")
	v, _ := c.fakeClient.Drain(context.Background(), hello, DrainRequest{})
	return v, c.drainErr
}

func (c *cancelRegisterClient) Deregister(context.Context, Handshake, DeregisterRequest) (Receipt, error) {
	c.order = append(c.order, "deregister")
	v, _ := c.fakeClient.Deregister(context.Background(), hello, DeregisterRequest{})
	return v, c.deregisterErr
}

// 业务自行退出时根上下文仍有效，Agent 仍须先取消并等注册结束，再执行下线。
func TestRunWaitsForRegistrationBeforeCleanup(t *testing.T) {
	client := &cancelRegisterClient{
		entered:  make(chan struct{}),
		returned: make(chan struct{}),
	}
	controller, _ := NewController(client, testServiceNode("auth", 9090))
	events := make(chan ConnectionEvent, 1)
	events <- connectedEvent()
	runner, _ := NewRunner(&fakeEventSource{events: events}, controller, nil)
	a := &Agent{
		Controller:  controller,
		Runner:      runner,
		Source:      testWatch(t),
		gracePeriod: "1s",
		serve: func(context.Context) error {
			<-client.entered
			return nil
		},
		shutdown: func(context.Context) error {
			client.order = append(client.order, "business shutdown")
			return nil
		},
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not cancel registration before cleanup")
	}
	want := []string{"register canceled", "drain", "business shutdown", "deregister"}
	if !reflect.DeepEqual(client.order, want) {
		t.Fatalf("unexpected cleanup order: %v", client.order)
	}
	if status := a.Status(); status.Connected || status.Registered {
		t.Fatalf("unexpected stopped state: %+v", status)
	}
}

// 每一步错误都保留阶段信息；摘流或业务关闭失败不阻止最终注销。
func TestFinishRunContinuesAfterCleanupErrors(t *testing.T) {
	drainErr := &SidecarAPIError{
		StatusCode: 409,
		Code:       "identity_conflict",
	}
	shutdownErr := errors.New("shutdown")
	deregisterErr := &SidecarAPIError{
		StatusCode: 409,
		Code:       "stale_generation",
	}
	serveErr := errors.New("serve")
	client := &cancelRegisterClient{
		drainErr:      drainErr,
		deregisterErr: deregisterErr,
	}
	controller, _ := NewController(client, testServiceNode("auth", 9090))
	registered(t, controller)
	a := &Agent{
		Controller:  controller,
		gracePeriod: "1s",
		shutdown: func(context.Context) error {
			client.order = append(client.order, "business shutdown")
			return shutdownErr
		},
	}
	err := a.finishRun(serveErr)
	for _, want := range []error{drainErr, shutdownErr, deregisterErr, serveErr} {
		if !errors.Is(err, want) {
			t.Fatalf("missing failure %v in %v", want, err)
		}
	}
	if !reflect.DeepEqual(client.order, []string{"drain", "business shutdown", "deregister"}) || IsShutdownConnectionError(err) {
		t.Fatalf("unexpected cleanup result: order=%v err=%v", client.order, err)
	}
}

type replacementStream struct{ count int }

func (s *replacementStream) Subscribe(context.Context) (<-chan ConnectionEvent, error) {
	s.count++
	ch := make(chan ConnectionEvent, 1)
	e := connectedEvent()
	if s.count > 1 {
		e.Handshake.SessionId = "replacement"
	}
	ch <- e
	return ch, nil
}

type staleOnce struct{ fakeClient }

func (s *staleOnce) Register(ctx context.Context, h Handshake, n ServiceNode) (Receipt, error) {
	if h.SessionId == hello.SessionId {
		return Receipt{}, &SidecarAPIError{
			StatusCode: 409,
			Code:       "stale_session",
		}
	}
	return s.fakeClient.Register(ctx, h, n)
}

func TestStaleSessionForcesNewWatch(t *testing.T) {
	source := &replacementStream{}
	client := &staleOnce{}
	c, _ := NewController(client, testServiceNode("auth", 9090))
	runner, _ := NewRunner(source, c, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	waitRegistered(t, c)
	cancel()
	<-done
	if source.count != 2 || len(client.registerCalls) != 1 || c.Status().DisconnectCount != 1 || c.Status().Connected {
		t.Fatal(c.Status())
	}
}

func TestOfflineTimeoutKeepsPendingIntent(t *testing.T) {
	f := &fakeClient{
		drainErr: &SidecarAPIError{
			StatusCode: 202,
			Code:       "offline_pending",
		},
	}
	c, _ := NewController(f, testServiceNode("auth", 9090))
	registered(t, c)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	err := c.Drain(ctx, "1s")
	if !errors.Is(err, context.DeadlineExceeded) || !apiCode(err, "offline_pending") || !c.Status().Stopping || c.Status().RemoteConfirmed || c.Status().OfflineAction != "drain" || len(f.drainCalls) != 1 {
		t.Fatal(err, c.Status())
	}
	f.drainErr = nil
	if err = c.Drain(t.Context(), "1s"); err != nil || !c.Status().RemoteConfirmed || len(f.registerCalls) != 1 {
		t.Fatal(err, c.Status())
	}
}
