package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeEventSource 提供可控连接事件流，便于验证 Runner 行为。
type fakeEventSource struct {
	// events 保存测试输入的连接事件序列。
	events chan ConnectionEvent
	// err 用于模拟订阅阶段直接失败。
	err error
}

// Subscribe 返回测试侧注入的事件通道。
func (s *fakeEventSource) Subscribe(ctx context.Context) (<-chan ConnectionEvent, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.events, nil
}

// TestRunnerReplaysRegisterOnReconnect 验证连接恢复时会触发 register 重放。
func TestRunnerReplaysRegisterOnReconnect(t *testing.T) {
	client := &fakeClient{}
	controller, err := NewController(client, testServiceNode("auth", 9090))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	source := &fakeEventSource{
		events: make(chan ConnectionEvent, 4),
	}
	runner, err := NewRunner(source, controller, nil)
	if err != nil {
		t.Fatalf("new runner failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runner.Run(ctx)
	}()
	source.events <- connectedEvent()
	source.events <- ConnectionEvent{Type: ConnectionEventTypeHeartbeat}
	source.events <- ConnectionEvent{
		Type:      ConnectionEventTypeDisconnected,
		Connected: false,
	}
	source.events <- connectedEvent()
	time.Sleep(50 * time.Millisecond)
	status := controller.Status()
	cancel()
	runErr := <-done
	if runErr == nil || !errors.Is(runErr, context.Canceled) {
		t.Fatalf("unexpected runner error: %v", runErr)
	}
	if got, want := len(client.registerCalls), 2; got != want {
		t.Fatalf("unexpected register call count: got=%d want=%d", got, want)
	}

	if !status.Connected || !status.Registered {
		t.Fatal("expected controller to be connected and registered after reconnect")
	}
	if got, want := status.DisconnectCount, 1; got != want {
		t.Fatalf("unexpected disconnect count: got=%d want=%d", got, want)
	}
	if got, want := status.RegisterReplayCount, 2; got != want {
		t.Fatalf("unexpected replay count: got=%d want=%d", got, want)
	}
	if got, want := status.LastEventType, ConnectionEventTypeConnected; got != want {
		t.Fatalf("unexpected last event type: got=%s want=%s", got, want)
	}
}

// TestRunnerKeepsConnectedWhenRegisterFails 验证登记失败不伪造 watch 断连。
func TestRunnerKeepsConnectedWhenRegisterFails(t *testing.T) {
	controller, err := NewController(&fakeClient{regErr: errors.New("register failed")}, testServiceNode("payment", 8080))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	source := &fakeEventSource{
		events: make(chan ConnectionEvent, 1),
	}
	errorCount := 0
	var lastError error
	runner, err := NewRunner(source, controller, func(ctx context.Context, err error) {
		errorCount++
		lastError = err
	})
	if err != nil {
		t.Fatalf("new runner failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runner.Run(ctx)
	}()
	source.events <- connectedEvent()
	time.Sleep(50 * time.Millisecond)
	status := controller.Status()
	cancel()
	<-done

	if !status.Connected || status.Registered || status.DisconnectCount != 0 {
		t.Fatalf("expected connected watch with unconfirmed registration: %+v", status)
	}
	if got, want := status.RegisterReplayFailureCount, 1; got != want {
		t.Fatalf("unexpected replay failure count: got=%d want=%d", got, want)
	}
	if got, want := status.LastErrorKind, "register_replay"; got != want {
		t.Fatalf("unexpected last error kind: got=%s want=%s", got, want)
	}
	if status.LastError == "" {
		t.Fatal("expected last error text to be recorded")
	}
	if got, want := errorCount, 1; got != want {
		t.Fatalf("unexpected error callback count: got=%d want=%d", got, want)
	}
	var replayErr *RegisterReplayError
	if !errors.As(lastError, &replayErr) {
		t.Fatalf("expected RegisterReplayError, got: %v", lastError)
	}
	if replayErr.ServiceName != "payment" || replayErr.ServicePort != 8080 {
		t.Fatalf("unexpected replay error payload: %+v", replayErr)
	}
}

// TestRunnerIgnoresHeartbeatEvents 验证 heartbeat 不会触发 register 重放或状态回退。
func TestRunnerIgnoresHeartbeatEvents(t *testing.T) {
	client := &fakeClient{}
	controller, err := NewController(client, testServiceNode("catalog", 7070))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	source := &fakeEventSource{
		events: make(chan ConnectionEvent, 2),
	}
	runner, err := NewRunner(source, controller, nil)
	if err != nil {
		t.Fatalf("new runner failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runner.Run(ctx)
	}()
	source.events <- connectedEvent()
	source.events <- ConnectionEvent{Type: ConnectionEventTypeHeartbeat}
	time.Sleep(50 * time.Millisecond)
	status := controller.Status()
	cancel()
	<-done
	if got, want := len(client.registerCalls), 1; got != want {
		t.Fatalf("unexpected register count after heartbeat: got=%d want=%d", got, want)
	}

	if !status.Connected || !status.Registered {
		t.Fatalf("expected controller to remain connected after heartbeat: %+v", status)
	}
	if got, want := status.LastEventType, ConnectionEventTypeHeartbeat; got != want {
		t.Fatalf("unexpected last event type after heartbeat: got=%s want=%s", got, want)
	}
}

// TestRunnerReturnsNilWhenEventSourceCloses 验证事件源关闭时运行循环会自然退出。
func TestRunnerReturnsNilWhenEventSourceCloses(t *testing.T) {
	controller, err := NewController(&fakeClient{}, testServiceNode("ops", 6063))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	events := make(chan ConnectionEvent)
	close(events)
	runner, err := NewRunner(&fakeEventSource{events: events}, controller, nil)
	if err != nil {
		t.Fatalf("new runner failed: %v", err)
	}
	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("expected nil error, got: %v", err)
	}
}

// TestRunnerPropagatesDisconnectedEventError 验证断连事件上的错误会被记录并回调。
func TestRunnerPropagatesDisconnectedEventError(t *testing.T) {
	controller, err := NewController(&fakeClient{}, testServiceNode("ops", 6064))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	eventErr := &WatchHTTPStatusError{StatusCode: 502}
	events := make(chan ConnectionEvent, 1)
	events <- ConnectionEvent{
		Type:      ConnectionEventTypeDisconnected,
		Connected: false,
		Err:       eventErr,
	}
	close(events)

	callbackCount := 0
	runner, err := NewRunner(&fakeEventSource{events: events}, controller, func(ctx context.Context, err error) {
		callbackCount++
		if !errors.Is(err, eventErr) {
			t.Fatalf("unexpected callback error: %v", err)
		}
	})
	if err != nil {
		t.Fatalf("new runner failed: %v", err)
	}
	if err := runner.Run(context.Background()); err != nil {
		t.Fatalf("expected nil error, got: %v", err)
	}
	status := controller.Status()
	if status.Connected || status.Registered {
		t.Fatalf("expected disconnected status, got: %+v", status)
	}
	if got, want := callbackCount, 1; got != want {
		t.Fatalf("unexpected callback count: got=%d want=%d", got, want)
	}
	if got, want := status.LastErrorKind, "watch_http_status"; got != want {
		t.Fatalf("unexpected last error kind: got=%s want=%s", got, want)
	}
}

// TestRunnerStopsOnAgentChange 确认同一进程不会在代理身份冲突后继续登记。
func TestRunnerStopsOnAgentChange(t *testing.T) {
	client := &fakeClient{}
	controller, err := NewController(client, testServiceNode("orders", 9090))
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan ConnectionEvent, 4)
	events <- connectedEvent()
	events <- ConnectionEvent{Type: ConnectionEventTypeDisconnected}
	changed := connectedEvent()
	changed.Handshake.AgentId = "other-agent"
	events <- changed
	events <- connectedEvent()
	close(events)
	runner, err := NewRunner(&fakeEventSource{events: events}, controller, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = runner.Run(t.Context()); !errors.Is(err, ErrOwnershipChanged) {
		t.Fatalf("代理身份冲突应停止重放，实际返回 %v", err)
	}
	if len(client.registerCalls) != 1 || !controller.Status().Stopping || controller.Status().RegistrationReady() {
		t.Fatalf("代理身份冲突后继续登记，登记次数 %d", len(client.registerCalls))
	}
}

// TestRunnerAcceptsNewRunOfSameAgent 验证同一代理重启可以重新登记。
func TestRunnerAcceptsNewRunOfSameAgent(t *testing.T) {
	client := &fakeClient{}
	controller, err := NewController(client, testServiceNode("orders", 9090))
	if err != nil {
		t.Fatal(err)
	}
	registered(t, controller)
	controller.OnDisconnected()
	next := hello
	next.AgentRunId = "run-2"
	next.SessionId = "next-session"
	if err = controller.OnConnected(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	s := controller.Status()
	if !s.RegistrationReady() || s.AgentRunId != next.AgentRunId || len(client.registerCalls) != 2 {
		t.Fatalf("代理重启后未恢复登记 %+v", s)
	}
}
