package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wire "github.com/fireflycore/go-control-contract/agent"
)

func envelope(code string, success bool, s *Receipt) []byte {
	b, _ := json.Marshal(wire.Envelope[*Receipt]{
		Version:     2,
		Code:        code,
		Success:     success,
		Data:        s,
		GeneratedAt: time.Now(),
	})
	return b
}

func TestApiClientRoutesAllOperations(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured string
		override   string
		want       string
		shutdown   bool
	}{
		{
			name: "default",
			want: "20s",
		},
		{
			name:     "shutdown",
			want:     "20s",
			shutdown: true,
		},
		{
			name:       "blank",
			configured: "  ",
			want:       "20s",
		},
		{
			name:       "configured",
			configured: " 10s ",
			want:       "10s",
		},
		{
			name:       "override",
			configured: "10s",
			override:   " 12s ",
			want:       "12s",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testAgentLifecycle(t, tc.configured, tc.override, tc.want, tc.shutdown)
		})
	}
}

// 在真实回环连接上对照状态快照、首次摘流命令和重试命令。
func testAgentLifecycle(t *testing.T, configured, override, want string, shutdown bool) {
	t.Helper()
	o := options("auth", 9090)
	cfg := SidecarAgentConfig{}
	var mu sync.Mutex
	var paths []string
	var state Receipt
	var watches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Error("unexpected query")
		}
		if r.URL.Path == "/watch" {
			watches.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: connected\ndata: "+connectedJSON+"\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		mu.Lock()
		defer mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		var h wire.Header
		if r.Method != "POST" || json.Unmarshal(raw, &h) != nil || h != header(hello) {
			t.Error("invalid command header")
		}
		paths = append(paths, r.URL.Path)
		var code string
		switch r.URL.Path {
		case "/register":
			n, err := wire.Decode[wire.RegisterCommand](raw)
			if err != nil || n.BindingDigest != registrationService(o.Service).Binding(o.App.Id, o.Protocol).Digest() {
				t.Error("invalid node", err)
			}
			state = serving(hello, n.ServiceNode)
			code = "registered"
		case "/ownership":
			q, err := wire.Decode[wire.OwnershipCommand](raw)
			if err != nil || q.NodeKey != state.Key() {
				t.Error("invalid query", err)
			}
			code = "ownership"
		case "/drain":
			d, err := wire.Decode[wire.DrainCommand](raw)
			if err != nil || d.DrainRequest != state.BuildDrainRequest(want) {
				t.Errorf("摘流请求与预期不符，期望宽限期 %q，实际 %+v，错误 %v", want, d.DrainRequest, err)
			}
			state.State = wire.StateDraining
			state.LeaseStatus = wire.LeaseStopped
			state.OfflineAction = wire.DrainAction
			if len(paths) == 3 {
				w.WriteHeader(202)
				w.Write(envelope("offline_pending", false, &state))
				return
			}
			code = "draining"
			state.RemoteConfirmed = true
		case "/deregister":
			d, err := wire.Decode[wire.DeregisterCommand](raw)
			if err != nil || d.DeregisterRequest != state.BuildDeregisterRequest() {
				t.Error("invalid deregister", err)
			}
			code = "deregistered"
			state.State = wire.StateDeregistered
			state.OfflineAction = wire.DeregisterAction
			state.RemoteConfirmed = true
		default:
			t.Error("unknown path")
		}
		w.Write(envelope(code, true, &state))
	}))
	defer server.Close()
	cfg.BaseURL = " " + server.URL + "/ "
	cfg.GracePeriod = configured
	a, err := New(o, cfg)
	if err != nil {
		t.Fatal(err)
	}
	a.ConfigureRun(SidecarAgentConfig{GracePeriod: override})
	if status := a.Status(); status.BaseURL != server.URL || status.GracePeriod != want || status.BindingDigest != registrationService(o.Service).Binding(o.App.Id, o.Protocol).Digest() {
		t.Fatalf("启动前的状态与生效配置不符 %+v", status)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if shutdown {
		errs := a.Start(ctx)
		waitRegistered(t, a.Controller)
		if err := a.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	} else {
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx) }()
		waitRegistered(t, a.Controller)
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	status := a.Status()
	raw, _ := json.Marshal(status)
	if strings.Contains(string(raw), hello.SessionId) || status.Connected || status.Registered || !status.Stopping || !status.RemoteConfirmed || status.State != wire.StateDeregistered || watches.Load() != 3 || !slices.Equal(paths, []string{"/register", "/ownership", "/drain", "/ownership", "/drain", "/ownership", "/deregister"}) {
		t.Fatal(paths, status, watches.Load())
	}
}

func TestRejectInconsistentReceipts(t *testing.T) {
	s := serving(hello, *testServiceNode("auth", 9090))
	good := string(envelope("registered", true, &s))
	for _, bad := range []string{
		"",
		"{}",
		"bad",
		good + "{}",
		strings.Replace(good, "registered", "ownership", 1),
		strings.Replace(good, "Serving", "Registered", 1),
		strings.Replace(good, `"slot_generation":7`, `"slot_generation":0`, 1),
		strings.Replace(good, `"version":2`, `"version":1`, 1),
		strings.Replace(good, `"success":true`, `"success":false`, 1),
		strings.Replace(good, "{", `{"success":true,`, 1),
		strings.Replace(good, "{", `{"unexpected":1,`, 1),
	} {
		if _, err := decodeSidecarResponse("/register", 200, []byte(bad)); !errors.Is(err, ErrInvalidReceipt) {
			t.Fatal("invalid response accepted", err)
		}
	}
	for _, code := range []string{"identity_conflict", "service_inactive", "stale_session", "stale_generation"} {
		_, err := decodeSidecarResponse("/register", 409, envelope(code, false, nil))
		if !apiCode(err, code) || retryable(err) {
			t.Fatal(err)
		}
	}
	if _, err := decodeSidecarResponse("/ownership", 202, envelope("registration_pending", false, nil)); !apiCode(err, "registration_pending") {
		t.Fatal(err)
	}
}

func TestHttpClientErrorPaths(t *testing.T) {
	ctx := t.Context()
	if _, err := NewHttpClient("://bad", time.Second).post(ctx, "/register", nil); err == nil {
		t.Fatal("bad url")
	}
	if _, err := NewHttpClient("", time.Second).post(ctx, "/register", make(chan int)); err == nil {
		t.Fatal("bad json")
	}
	if _, err := NewHttpClient("", time.Second).post(ctx, "/register", strings.Repeat("x", 65536)); err == nil {
		t.Fatal("large request")
	}
	for _, url := range []string{
		"http://other/watch",
		"http://user:pass@host/watch",
		"http://host/watch?key=x",
		"https://host/watch",
	} {
		if validateEndpoints(SidecarAgentConfig{
			BaseURL:  "http://host",
			WatchURL: url,
		}) == nil {
			t.Fatal("unsafe URL")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/register", "/watch":
			http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
		case "/ownership":
			io.WriteString(w, strings.Repeat(" ", 256<<10)+string(envelope("ownership", true, nil)))
		default:
			t.Error("redirect followed")
		}
	}))
	defer server.Close()
	api := NewApiClient(NewHttpClient(server.URL, time.Second))
	n := testServiceNode("auth", 9090)
	if _, err := api.Register(ctx, hello, *n); err == nil {
		t.Fatal("redirect")
	}
	if _, err := api.Ownership(ctx, hello, n.Key()); err == nil {
		t.Fatal("oversize")
	}
	if err := NewWatchSource(server.URL+"/watch", time.Second).watchOnce(ctx, make(chan ConnectionEvent, 1)); err == nil {
		t.Fatal("watch redirect")
	}
}

func TestInvalidRefusalIsNeverAnOwnershipMiss(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		io.WriteString(w, "service_not_found "+hello.SessionId)
	}))
	defer server.Close()
	api := NewApiClient(NewHttpClient(server.URL, time.Second))
	_, err := api.Ownership(t.Context(), hello, testServiceNode("auth", 9090).Key())
	if !errors.Is(err, ErrInvalidReceipt) || apiCode(err, "service_not_found") || retryable(err) || strings.Contains(err.Error(), hello.SessionId) {
		t.Fatal(err)
	}
}
