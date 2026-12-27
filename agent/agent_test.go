package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDefaultSidecarAgentConfig(t *testing.T) {
	config := DefaultSidecarAgentConfig("")
	if got, want := config.BaseURL, DefaultAdminBaseURL; got != want {
		t.Fatalf("unexpected base url: got=%s want=%s", got, want)
	}
	if got, want := config.WatchURL, DefaultAdminBaseURL+DefaultWatchPath; got != want {
		t.Fatalf("unexpected watch url: got=%s want=%s", got, want)
	}
	if got, want := config.CapabilityPath, DefaultCapabilityPath; got != want {
		t.Fatalf("unexpected capability path: got=%s want=%s", got, want)
	}
	if config.GracePeriod != "20s" {
		t.Fatalf("默认摘流宽限期应为 20s，实际为 %q", config.GracePeriod)
	}
}

func TestNewRejectsInvalidGracePeriod(t *testing.T) {
	o := options("auth", 9090)
	cfg := candidate(t, capability(o))
	for _, grace := range []string{"0s", "-1s", "invalid"} {
		cfg.GracePeriod = grace
		if _, err := New(o, cfg); err == nil {
			t.Errorf("接受了无效的摘流宽限期 %q", grace)
		}
	}
}

func TestAgentShutdownDelegatesToController(t *testing.T) {
	client := &fakeClient{}
	controller, err := NewController(client, testServiceNode("order", 7070))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	registered(t, controller)
	agent := &Agent{
		Controller:  controller,
		gracePeriod: "12s",
	}
	if err := agent.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if got, want := len(client.drainCalls), 1; got != want {
		t.Fatalf("unexpected drain call count: got=%d want=%d", got, want)
	}
	if got, want := len(client.deregisterCalls), 1; got != want {
		t.Fatalf("unexpected deregister call count: got=%d want=%d", got, want)
	}
}

func TestAgentShutdownBeforeRegistration(t *testing.T) {
	client := &fakeClient{}
	controller, err := NewController(client, testServiceNode("stock", 7071))
	if err != nil {
		t.Fatal(err)
	}
	agent := &Agent{Controller: controller}
	if err := agent.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if client.queries != 0 || len(client.drainCalls) != 0 || len(client.deregisterCalls) != 0 {
		t.Fatal("未发起过登记，不应查询归属、摘流或注销")
	}
}

func TestAgentShutdownReturnsDrainError(t *testing.T) {
	drainErr := errors.New("drain failed")
	controller, _ := NewController(&fakeClient{drainErr: drainErr}, testServiceNode("stock", 7071))
	registered(t, controller)
	agent := &Agent{
		Controller:  controller,
		gracePeriod: "5s",
	}
	if err := agent.Shutdown(context.Background()); !errors.Is(err, drainErr) {
		t.Fatalf("expected drain error, got: %v", err)
	}
}

func TestAgentStartWrapsRunnerError(t *testing.T) {
	controller, err := NewController(&fakeClient{}, testServiceNode("inventory", 5050))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	agent := &Agent{
		Controller: controller,
		Runner: &Runner{
			source:     failingEventSource{},
			controller: controller,
		},
		errors: make(chan error, 1),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	errCh := agent.Start(ctx)
	err = <-errCh
	var lifecycleErr *LifecycleRunError
	if !errors.As(err, &lifecycleErr) {
		t.Fatalf("expected LifecycleRunError, got: %v", err)
	}
	if !errors.Is(lifecycleErr, context.DeadlineExceeded) {
		t.Fatalf("expected wrapped deadline exceeded, got: %v", lifecycleErr)
	}
}

func TestAgentRunTriggersBusinessAndAgentShutdown(t *testing.T) {
	client := &fakeClient{}
	controller, err := NewController(client, testServiceNode("billing", 6060))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	shutdownCalled := false
	agent := &Agent{
		Controller: controller,
		Source:     testWatch(t),
		Runner: &Runner{
			source: &fakeEventSource{
				events: readyEvents(),
			},
			controller: controller,
		},
		gracePeriod: "15s",
		serve: func(ctx context.Context) error {
			deadline := time.Now().Add(time.Second)
			for !controller.Status().Registered {
				if time.Now().After(deadline) {
					return errors.New("registration timeout")
				}
				time.Sleep(time.Millisecond)
			}
			return nil
		},
		shutdown: func(ctx context.Context) error {
			shutdownCalled = true
			return nil
		},
		errors: make(chan error, 1),
	}
	if err := agent.Run(context.Background()); err != nil {
		t.Fatalf("run failed: %v", err)
	}
	if !shutdownCalled {
		t.Fatal("expected shutdown hook to be called")
	}
	if got, want := len(client.drainCalls), 1; got != want {
		t.Fatalf("unexpected drain call count: got=%d want=%d", got, want)
	}
	if got, want := len(client.deregisterCalls), 1; got != want {
		t.Fatalf("unexpected deregister call count: got=%d want=%d", got, want)
	}
}

func TestAgentRunWaitsForServeAfterLifecycleChannelClosed(t *testing.T) {
	client := &fakeClient{}
	controller, err := NewController(client, testServiceNode("settlement", 6062))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	releaseServe := make(chan struct{})
	agent := &Agent{
		Controller: controller,
		Runner: &Runner{
			source: &fakeEventSource{
				events: closedConnectionEvents(),
			},
			controller: controller,
		},
		gracePeriod: "7s",
		serve: func(ctx context.Context) error {
			<-releaseServe
			return nil
		},
		errors: make(chan error, 1),
	}
	done := make(chan error, 1)
	go func() {
		done <- agent.Run(context.Background())
	}()
	time.Sleep(30 * time.Millisecond)
	close(releaseServe)
	if err := <-done; err != nil {
		t.Fatalf("expected nil error, got: %v", err)
	}
	if got := len(client.drainCalls); got != 0 {
		t.Fatalf("unexpected drain before registration, got=%d", got)
	}
}

func TestAgentRunWrapsServeError(t *testing.T) {
	controller, err := NewController(&fakeClient{}, testServiceNode("catalog", 5050))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	serveErr := errors.New("serve failed")
	agent := &Agent{
		Controller: controller,
		Runner: &Runner{
			source: &fakeEventSource{
				events: make(chan ConnectionEvent),
			},
			controller: controller,
		},
		serve:  func(ctx context.Context) error { return serveErr },
		errors: make(chan error, 1),
	}
	err = agent.Run(context.Background())
	var runErr *AgentRunError
	if !errors.As(err, &runErr) {
		t.Fatalf("expected AgentRunError, got: %v", err)
	}
	if runErr.Stage != AgentRunStageServe || !errors.Is(runErr, serveErr) {
		t.Fatalf("unexpected run error: %+v", runErr)
	}
}

func TestAgentConfigureRunOverridesRuntimeHooks(t *testing.T) {
	controller, err := NewController(&fakeClient{}, testServiceNode("catalog", 5050))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	runner := &Runner{
		source:     failingEventSource{},
		controller: controller,
	}
	called := false
	agent := &Agent{
		Controller: controller,
		Runner:     runner,
		errors:     make(chan error, 1),
	}
	agent.ConfigureRun(SidecarAgentConfig{
		GracePeriod: "30s",
		OnError: func(ctx context.Context, err error) {
			called = true
		},
	})
	if got, want := agent.Status().GracePeriod, "30s"; got != want {
		t.Fatalf("unexpected grace period: got=%s want=%s", got, want)
	}
	if runner.onError == nil {
		t.Fatal("expected runner onError to be configured")
	}
	runner.onError(context.Background(), errors.New("boom"))
	if !called {
		t.Fatal("expected configured onError to be invoked")
	}
}

func TestAgentConfigureRunOverridesServeAndShutdown(t *testing.T) {
	controller, err := NewController(&fakeClient{}, testServiceNode("profile", 6061))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	agent := &Agent{
		Controller: controller,
		Runner: &Runner{
			controller: controller,
		},
	}

	serveCalled := false
	shutdownCalled := false
	agent.ConfigureRun(SidecarAgentConfig{
		Serve: func(ctx context.Context) error {
			serveCalled = true
			return nil
		},
		Shutdown: func(ctx context.Context) error {
			shutdownCalled = true
			return nil
		},
		GracePeriod: "18s",
	})

	if got, want := agent.Status().GracePeriod, "18s"; got != want {
		t.Fatalf("unexpected grace period: got=%s want=%s", got, want)
	}
	if err := agent.serve(context.Background()); err != nil {
		t.Fatalf("serve failed: %v", err)
	}
	if err := agent.shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	if !serveCalled || !shutdownCalled {
		t.Fatalf("expected serve and shutdown to be replaced, got serve=%v shutdown=%v", serveCalled, shutdownCalled)
	}
}

func TestAgentDrainAndDeregisterDelegateToController(t *testing.T) {
	client := &fakeClient{}
	controller, err := NewController(client, testServiceNode("coupon", 8088))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	registered(t, controller)
	agent := &Agent{
		Controller:  controller,
		gracePeriod: "9s",
	}
	if err := agent.Drain(context.Background()); err != nil {
		t.Fatalf("drain failed: %v", err)
	}
	if err := agent.Deregister(context.Background()); err != nil {
		t.Fatalf("deregister failed: %v", err)
	}
	if got, want := len(client.drainCalls), 1; got != want {
		t.Fatalf("unexpected drain count: got=%d want=%d", got, want)
	}
	if got, want := client.drainCalls[0].GracePeriod, "9s"; got != want {
		t.Fatalf("unexpected grace period: got=%s want=%s", got, want)
	}
	if got, want := len(client.deregisterCalls), 1; got != want {
		t.Fatalf("unexpected deregister count: got=%d want=%d", got, want)
	}
}

func TestAgentRunReturnsLifecycleStageError(t *testing.T) {
	controller, err := NewController(&fakeClient{}, testServiceNode("ledger", 8181))
	if err != nil {
		t.Fatalf("new controller failed: %v", err)
	}
	agent := &Agent{
		Controller: controller,
		Runner: &Runner{
			source:     failingEventSource{},
			controller: controller,
		},
		errors: make(chan error, 1),
	}

	err = agent.Run(context.Background())
	var runErr *AgentRunError
	if !errors.As(err, &runErr) {
		t.Fatalf("expected AgentRunError, got: %v", err)
	}
	if runErr.Stage != AgentRunStageLifecycle {
		t.Fatalf("unexpected run error stage: %+v", runErr)
	}
}

func TestAgentStartRequiresRunner(t *testing.T) {
	agent := &Agent{}
	err := <-agent.Start(context.Background())
	var lifecycleErr *LifecycleRunError
	if !errors.As(err, &lifecycleErr) {
		t.Fatalf("expected LifecycleRunError, got: %v", err)
	}
	if lifecycleErr.Error() == "" {
		t.Fatal("expected non-empty lifecycle error text")
	}
}

// failingEventSource 用于模拟生命周期事件源初始化失败。
type failingEventSource struct{}

func (failingEventSource) Subscribe(ctx context.Context) (<-chan ConnectionEvent, error) {
	return nil, context.DeadlineExceeded
}

func closedConnectionEvents() chan ConnectionEvent {
	ch := make(chan ConnectionEvent)
	close(ch)
	return ch
}

func readyEvents() chan ConnectionEvent {
	ch := make(chan ConnectionEvent, 1)
	ch <- connectedEvent()
	return ch
}

func testWatch(t *testing.T) *WatchSource {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: connected\ndata: "+connectedJSON+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(h.Close)
	return NewWatchSource(h.URL, time.Second)
}
