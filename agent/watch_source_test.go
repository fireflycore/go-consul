package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const connectedJSON = `{"version":2,"event":"connected","agent_id":"a:z:127.0.0.1","agent_run_id":"run","session_id":"private-session","generated_at":"2026-12-26T00:00:00Z"}`

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func initSSEOKResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     http.StatusText(http.StatusOK),
		Header: http.Header{
			"Content-Type": []string{"text/event-stream"},
		},
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

// TestWatchSourceParsesStructuredSSE 验证 watch 事件源会解析结构化 SSE 并区分 heartbeat。
func TestWatchSourceParsesStructuredSSE(t *testing.T) {
	connectedReady := true
	connectedAt := time.Now().UTC()
	heartbeatAt := connectedAt.Add(5 * time.Second)
	connectedPayload, _ := json.Marshal(watchEventPayload{
		Version:        2,
		Handshake:      &hello,
		Event:          ConnectionEventTypeConnected,
		Message:        "watch stream established",
		Service:        "sidecar-agent",
		Status:         "ready",
		LifecycleState: "running",
		Ready:          &connectedReady,
		GeneratedAt:    connectedAt,
	})
	heartbeatPayload, _ := json.Marshal(watchEventPayload{
		Version:     2,
		Event:       ConnectionEventTypeHeartbeat,
		Message:     "watch stream is alive",
		Service:     "sidecar-agent",
		GeneratedAt: heartbeatAt,
	})
	var callCount atomic.Int32
	// 创建待测 watch 事件源。
	source := NewWatchSource("http://sidecar.local/watch", 10*time.Millisecond)
	source.client = &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.Method != http.MethodGet {
				t.Fatalf("unexpected method: %s", request.Method)
			}
			if got := request.Header.Get("Accept"); got != "text/event-stream" {
				t.Fatalf("unexpected accept header: %q", got)
			}
			callCount.Add(1)
			return initSSEOKResponse(
				"id: 1\n" +
					"event: connected\n" +
					"data: " + string(connectedPayload) + "\n\n" +
					"id: 2\n" +
					"event: heartbeat\n" +
					"data: " + string(heartbeatPayload) + "\n\n",
			), nil
		}),
	}
	// 创建带超时上下文，避免测试阻塞。
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	// 订阅事件流。
	events, err := source.Subscribe(ctx)
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	// 第一条事件应该是 connected。
	first := <-events
	if first.Type != ConnectionEventTypeConnected || !first.Connected {
		t.Fatalf("expected first event to be connected, got: %+v", first)
	}
	if first.EventId != "1" || first.Service != "sidecar-agent" || first.Status != "ready" || first.LifecycleState != "running" {
		t.Fatalf("unexpected connected payload: %+v", first)
	}
	if first.Ready == nil || !*first.Ready {
		t.Fatalf("expected ready flag in connected event: %+v", first)
	}
	// 第二条事件应为 heartbeat。
	second := <-events
	if second.Type != ConnectionEventTypeHeartbeat || second.Connected {
		t.Fatalf("expected heartbeat event, got: %+v", second)
	}
	if second.EventId != "2" {
		t.Fatalf("unexpected heartbeat event id: %+v", second)
	}
	// 当前轮流结束后应收到一条 disconnected 事件，再进入下一轮重连。
	third := <-events
	if third.Type != ConnectionEventTypeDisconnected || third.Connected {
		t.Fatalf("expected disconnected event after stream closed, got: %+v", third)
	}
	if got := callCount.Load(); got < 1 {
		t.Fatalf("expected at least one watch request, got=%d", got)
	}
}

func TestWatchSourceRejectsLegacyConnectedFrame(t *testing.T) {
	for _, data := range []string{
		"ok",
		strings.Replace(connectedJSON, "private-session", "", 1),
		strings.Replace(connectedJSON, `"version":2`, `"version":1`, 1),
		strings.Replace(connectedJSON, "{", `{"extra":1,`, 1),
		strings.Repeat("a", 129<<10),
	} {
		source := NewWatchSource("http://sidecar.local/watch", time.Second)
		source.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			return initSSEOKResponse("event: connected\ndata: " + data + "\n\n"), nil
		})
		events := make(chan ConnectionEvent, 1)
		if err := source.watchOnce(t.Context(), events); err == nil || len(events) != 0 || strings.Contains(err.Error(), hello.SessionId) {
			t.Fatal("accepted invalid event or leaked data")
		}
	}
}

// TestWatchSourceReturnsHTTPStatusError 验证非 200 响应会返回可分类错误。
func TestWatchSourceReturnsHTTPStatusError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Error(writer, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	source := NewWatchSource(server.URL, 10*time.Millisecond)
	err := source.watchOnce(context.Background(), make(chan ConnectionEvent, 1))
	var statusErr *WatchHTTPStatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("expected WatchHTTPStatusError, got: %v", err)
	}
	if statusErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unexpected status code: %+v", statusErr)
	}
}

// TestWatchSourceReturnsStreamClosedError 验证 EOF 会被分类为可识别的 stream closed 错误。
func TestWatchSourceReturnsStreamClosedError(t *testing.T) {
	source := NewWatchSource("http://sidecar.local/watch", 10*time.Millisecond)
	source.client = &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return initSSEOKResponse("event: connected\ndata: " + connectedJSON + "\n\n"), nil
		}),
	}
	err := source.watchOnce(context.Background(), make(chan ConnectionEvent, 2))
	if !errors.Is(err, ErrWatchStreamClosed) {
		t.Fatalf("expected ErrWatchStreamClosed, got: %v", err)
	}
}

// TestWatchSourceSubscribeEmitsDisconnectedOnHTTPStatusError 验证订阅循环会把 HTTP 状态错误转换成断连事件。
func TestWatchSourceSubscribeEmitsDisconnectedOnHTTPStatusError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Error(writer, "bad gateway", http.StatusBadGateway)
	}))
	defer server.Close()
	source := NewWatchSource(server.URL, 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	events, err := source.Subscribe(ctx)
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	event := <-events
	if event.Type != ConnectionEventTypeDisconnected || event.Connected {
		t.Fatalf("expected disconnected event, got: %+v", event)
	}
	var statusErr *WatchHTTPStatusError
	if !errors.As(event.Err, &statusErr) {
		t.Fatalf("expected WatchHTTPStatusError in event error, got: %v", event.Err)
	}
}

// TestWatchSourceSubscribeReconnectsAfterBackoff 验证订阅循环会在退避后发起下一次重连。
func TestWatchSourceSubscribeReconnectsAfterBackoff(t *testing.T) {
	// 统计服务端被访问次数，用于确认客户端确实发起了重连。
	var callCount atomic.Int32
	// 记录每次请求到达时间，用于断言是否经过了退避间隔。
	requestTimes := make(chan time.Time, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// 为每次 watch 请求分配顺序号。
		current := callCount.Add(1)
		// 把请求到达时间写入测试通道，供后续比较退避间隔。
		requestTimes <- time.Now()
		if current == 1 {
			// 第一次请求主动返回 503，制造一次需要退避重连的失败。
			http.Error(writer, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		// 第二次请求开始恢复正常 SSE 输出，模拟重连成功。
		writer.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := writer.(http.Flusher)
		if !ok {
			t.Fatal("expected flusher")
		}
		// 输出最小 connected 事件，驱动客户端产生恢复成功事件。
		_, _ = writer.Write([]byte("event: connected\n"))
		_, _ = writer.Write([]byte("data: " + connectedJSON + "\n\n"))
		flusher.Flush()
	}))
	defer server.Close()

	// 显式指定一个较容易观测的退避间隔。
	reconnectInterval := 40 * time.Millisecond
	// 创建待测 watch 事件源。
	source := NewWatchSource(server.URL, reconnectInterval)
	// 给整个订阅流程一个总超时，避免测试阻塞。
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	// 开始订阅事件流。
	events, err := source.Subscribe(ctx)
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}

	// 首条事件应来自第一次失败后的 disconnected 通知。
	first := <-events
	if first.Type != ConnectionEventTypeDisconnected {
		t.Fatalf("expected first event to be disconnected, got: %+v", first)
	}
	// 第二条事件应来自退避后重连成功的 connected 通知。
	second := <-events
	if second.Type != ConnectionEventTypeConnected {
		t.Fatalf("expected second event to be connected, got: %+v", second)
	}

	// 读取第一次失败请求的到达时间。
	firstRequestAt := <-requestTimes
	// 读取第二次重连请求的到达时间。
	secondRequestAt := <-requestTimes
	// 断言两次请求之间至少经历了设定的退避时间。
	if secondRequestAt.Sub(firstRequestAt) < reconnectInterval {
		t.Fatalf("expected reconnect backoff >= %s, got %s", reconnectInterval, secondRequestAt.Sub(firstRequestAt))
	}
}

// TestWatchSourceSubscribeEmitsRepeatedDisconnectedEvents 验证重复失败时会持续发出断连事件。
func TestWatchSourceSubscribeEmitsRepeatedDisconnectedEvents(t *testing.T) {
	// 统计失败请求次数，用于确认客户端不是只尝试一次。
	var callCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// 每次请求都计数，便于最后断言重复失败期间确实发生了多次重试。
		callCount.Add(1)
		// 持续返回 502，制造重复失败场景。
		http.Error(writer, "bad gateway", http.StatusBadGateway)
	}))
	defer server.Close()

	// 使用较短重连间隔，加快重复失败场景下的测试收敛速度。
	source := NewWatchSource(server.URL, 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	// 开始订阅事件流。
	events, err := source.Subscribe(ctx)
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}

	// 统计收到的 disconnected 事件次数。
	disconnectedCount := 0
	// 设置一个局部超时，确保测试能及时失败而不是无限等待。
	deadline := time.After(120 * time.Millisecond)
	for disconnectedCount < 2 {
		select {
		case event := <-events:
			// 连续失败期间收到的事件都应为 disconnected。
			if event.Type != ConnectionEventTypeDisconnected {
				t.Fatalf("expected disconnected event, got: %+v", event)
			}
			// 每收到一次断连事件就累加一次计数。
			disconnectedCount++
		case <-deadline:
			// 若迟迟收不到第二次断连事件，说明重复失败重试链路存在缺口。
			t.Fatalf("expected repeated disconnected events, got=%d", disconnectedCount)
		}
	}
	// 服务端被访问次数至少应达到两次，证明客户端确实执行了重复重连尝试。
	if got := callCount.Load(); got < 2 {
		t.Fatalf("expected at least two subscribe attempts, got=%d", got)
	}
}

// TestWatchSourceSubscribeRequiresURL 验证空 watch URL 会在订阅前直接返回错误。
func TestWatchSourceSubscribeRequiresURL(t *testing.T) {
	source := NewWatchSource("", 10*time.Millisecond)
	if _, err := source.Subscribe(context.Background()); !errors.Is(err, ErrWatchURLRequired) {
		t.Fatalf("expected ErrWatchURLRequired, got: %v", err)
	}
}

// TestWatchSourceSubscribeWithCanceledContextClosesQuietly 验证已取消上下文下订阅协程会安静退出。
func TestWatchSourceSubscribeWithCanceledContextClosesQuietly(t *testing.T) {
	source := NewWatchSource("http://127.0.0.1:65535/watch", 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	events, err := source.Subscribe(ctx)
	if err != nil {
		t.Fatalf("subscribe failed: %v", err)
	}
	select {
	case _, ok := <-events:
		if ok {
			t.Fatal("expected closed events channel")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected events channel to close quickly")
	}
}

// TestWatchSourceWatchOnceParsesLastFrameWithoutTrailingBlank 验证最后一帧即使没有额外空行也会被派发。
func TestWatchSourceWatchOnceParsesLastFrameWithoutTrailingBlank(t *testing.T) {
	events := make(chan ConnectionEvent, 2)
	source := NewWatchSource("http://sidecar.local/watch", 10*time.Millisecond)
	source.client = &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return initSSEOKResponse(": keepalive\ninvalid-line-without-colon\nevent: connected\nid: final-1\ndata: " + connectedJSON + ""), nil
		}),
	}
	err := source.watchOnce(context.Background(), events)
	if !errors.Is(err, ErrWatchStreamClosed) {
		t.Fatalf("expected stream closed error, got: %v", err)
	}
	event := <-events
	if event.Type != ConnectionEventTypeConnected || event.EventId != "final-1" {
		t.Fatalf("unexpected parsed last frame event: %+v", event)
	}
}

// TestWatchSourceWatchOnceStopsOnCanceledContext 验证读取过程中上下文取消会及时终止。
func TestWatchSourceWatchOnceStopsOnCanceledContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		flusher, ok := writer.(http.Flusher)
		if !ok {
			t.Fatal("expected flusher")
		}
		_, _ = writer.Write([]byte("event: connected\n"))
		_, _ = writer.Write([]byte("data: " + connectedJSON + "\n\n"))
		flusher.Flush()
		time.Sleep(100 * time.Millisecond)
	}))
	defer server.Close()

	source := NewWatchSource(server.URL, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan ConnectionEvent, 2)
	done := make(chan error, 1)
	go func() {
		done <- source.watchOnce(ctx, events)
	}()
	<-events
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context canceled, got: %v", err)
	}
}

// TestWatchSourceWatchOnceReturnsRequestBuildError 验证非法 URL 会在构造请求阶段失败。
func TestWatchSourceWatchOnceReturnsRequestBuildError(t *testing.T) {
	source := NewWatchSource("://bad-url", 10*time.Millisecond)
	if err := source.watchOnce(context.Background(), make(chan ConnectionEvent, 1)); err == nil {
		t.Fatal("expected request build error")
	}
}

// TestWatchSourceWatchOnceSupportsLargeFrame 验证超长帧不会再被默认 64K 限制截断。
func TestWatchSourceWatchOnceSupportsLargeFrame(t *testing.T) {
	largeMessage := strings.Repeat("x", 70*1024)
	largePayload, err := json.Marshal(watchEventPayload{
		Version:     2,
		Handshake:   &hello,
		Event:       ConnectionEventTypeConnected,
		GeneratedAt: time.Now(),
		Message:     largeMessage,
	})
	if err != nil {
		t.Fatalf("marshal payload failed: %v", err)
	}
	events := make(chan ConnectionEvent, 1)
	source := NewWatchSource("http://sidecar.local/watch", 10*time.Millisecond)
	source.client = &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return initSSEOKResponse("event: connected\ndata: " + string(largePayload) + "\n\n"), nil
		}),
	}
	err = source.watchOnce(context.Background(), events)
	if !errors.Is(err, ErrWatchStreamClosed) {
		t.Fatalf("expected stream closed error, got: %v", err)
	}
	event := <-events
	if event.Type != ConnectionEventTypeConnected || !event.Connected {
		t.Fatalf("expected connected event, got: %+v", event)
	}
	if event.Message != largeMessage {
		t.Fatalf("unexpected large message length: got=%d want=%d", len(event.Message), len(largeMessage))
	}
}

// TestWatchSourceWatchOnceHandlesEmptyStreamEOF 验证空响应体会被视为正常流结束，而不是卡住或产出脏事件。
func TestWatchSourceWatchOnceHandlesEmptyStreamEOF(t *testing.T) {
	events := make(chan ConnectionEvent, 1)
	source := NewWatchSource("http://sidecar.local/watch", 10*time.Millisecond)
	source.client = &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return initSSEOKResponse(""), nil
		}),
	}
	err := source.watchOnce(context.Background(), events)
	if !errors.Is(err, ErrWatchStreamClosed) {
		t.Fatalf("expected ErrWatchStreamClosed, got: %v", err)
	}
	select {
	case event := <-events:
		t.Fatalf("expected no events for empty stream, got: %+v", event)
	default:
	}
}

// TestWatchSourceWatchOnceIgnoresInvalidLastLineAtEOF 验证尾部非法行在 EOF 时会被宽容忽略。
func TestWatchSourceWatchOnceIgnoresInvalidLastLineAtEOF(t *testing.T) {
	events := make(chan ConnectionEvent, 1)
	source := NewWatchSource("http://sidecar.local/watch", 10*time.Millisecond)
	source.client = &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return initSSEOKResponse("invalid-line-without-colon"), nil
		}),
	}
	err := source.watchOnce(context.Background(), events)
	if !errors.Is(err, ErrWatchStreamClosed) {
		t.Fatalf("expected ErrWatchStreamClosed, got: %v", err)
	}
	select {
	case event := <-events:
		t.Fatalf("expected invalid last line to be ignored, got: %+v", event)
	default:
	}
}

// TestWatchSourceWatchOnceReturnsParseErrorForMalformedStructuredPayload 验证结构化坏帧会沿 watchOnce 原样向上返回。
func TestWatchSourceWatchOnceReturnsParseErrorForMalformedStructuredPayload(t *testing.T) {
	events := make(chan ConnectionEvent, 1)
	source := NewWatchSource("http://sidecar.local/watch", 10*time.Millisecond)
	source.client = &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return initSSEOKResponse("id: broken-1\nevent: connected\ndata: {\"event\":\"connected\"\n\n"), nil
		}),
	}
	err := source.watchOnce(context.Background(), events)
	var parseErr *WatchEventParseError
	if !errors.As(err, &parseErr) {
		t.Fatalf("expected WatchEventParseError, got: %v", err)
	}
	if parseErr.EventType != ConnectionEventTypeConnected || parseErr.EventId != "broken-1" {
		t.Fatalf("unexpected parse error payload: %+v", parseErr)
	}
}

// TestWatchSourceWatchOnceJoinsMultiLineData 验证多行 data 会按 SSE 规则拼回单个 payload。
func TestWatchSourceWatchOnceJoinsMultiLineData(t *testing.T) {
	events := make(chan ConnectionEvent, 1)
	source := NewWatchSource("http://sidecar.local/watch", 10*time.Millisecond)
	source.client = &http.Client{
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			return initSSEOKResponse(
				"event: connected\ndata: {\"message\":\"joined payload\",\ndata: " + connectedJSON[1:] + "\n\n",
			), nil
		}),
	}
	err := source.watchOnce(context.Background(), events)
	if !errors.Is(err, ErrWatchStreamClosed) {
		t.Fatalf("expected ErrWatchStreamClosed, got: %v", err)
	}
	event := <-events
	if event.Type != ConnectionEventTypeConnected || event.Message != "joined payload" {
		t.Fatalf("unexpected joined payload event: %+v", event)
	}
}

// TestEmitWatchEventIgnoresEmptyFrame 验证纯空帧不会输出任何事件。
func TestEmitWatchEventIgnoresEmptyFrame(t *testing.T) {
	ctx := context.Background()
	events := make(chan ConnectionEvent, 1)
	if err := emitWatchEvent(ctx, events, "", "", nil); err != nil {
		t.Fatalf("emitWatchEvent failed: %v", err)
	}
	select {
	case event := <-events:
		t.Fatalf("expected no event, got: %+v", event)
	default:
	}
}

// TestEmitWatchEventReturnsParseErrorForMalformedStructuredPayload 验证结构化坏帧会返回可分类错误。
func TestEmitWatchEventReturnsParseErrorForMalformedStructuredPayload(t *testing.T) {
	ctx := context.Background()
	events := make(chan ConnectionEvent, 1)
	err := emitWatchEvent(ctx, events, "connected", "42", []string{`{"event":"connected"`})
	var parseErr *WatchEventParseError
	if !errors.As(err, &parseErr) {
		t.Fatalf("expected WatchEventParseError, got: %v", err)
	}
	if parseErr.EventType != "connected" || parseErr.EventId != "42" {
		t.Fatalf("unexpected parse error payload: %+v", parseErr)
	}
}

// TestEmitWatchEventRejectsUnknownMessage 验证拒绝未知 message 帧。
func TestEmitWatchEventRejectsUnknownMessage(t *testing.T) {
	ctx := context.Background()
	events := make(chan ConnectionEvent, 1)
	if err := emitWatchEvent(ctx, events, "", "ignored-1", []string{"not-ok"}); err == nil {
		t.Fatalf("unexpected emit error: %v", err)
	}
	select {
	case event := <-events:
		t.Fatalf("expected no event, got: %+v", event)
	default:
	}
}

// TestEmitWatchEventReturnsContextError 验证派发阶段若上下文已取消会返回取消错误。
func TestEmitWatchEventReturnsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	events := make(chan ConnectionEvent)
	if err := emitWatchEvent(ctx, events, "connected", "evt-1", []string{"ok"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context canceled, got: %v", err)
	}
}

// TestTrimSSEFieldValue 验证 SSE 字段值只会裁掉一个可选前导空格。
func TestTrimSSEFieldValue(t *testing.T) {
	if got := trimSSEFieldValue(" hello"); got != "hello" {
		t.Fatalf("expected one leading space to be trimmed, got: %q", got)
	}
	if got := trimSSEFieldValue("  hello"); got != " hello" {
		t.Fatalf("expected only one leading space to be trimmed, got: %q", got)
	}
	if got := trimSSEFieldValue("\thello"); got != "\thello" {
		t.Fatalf("expected non-space prefix to be preserved, got: %q", got)
	}
}
