package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"time"

	wire "github.com/fireflycore/go-control-contract/agent"
)

var (
	// ErrWatchURLRequired 表示业务侧未提供本地 `/watch` 地址。
	ErrWatchURLRequired = errors.New("watch url is required")
	// ErrWatchStreamClosed 表示当前 watch 流已由服务端关闭，调用方应进入下一轮重连。
	ErrWatchStreamClosed = errors.New("watch stream closed")
)

// WatchHTTPStatusError 表示 `/watch` 接口返回了非 200 状态码。
type WatchHTTPStatusError struct {
	// StatusCode 表示 HTTP 状态码。
	StatusCode int
	// Status 表示原始 HTTP 状态文本。
	Status string
}

// Error 返回可读错误文本。
func (e *WatchHTTPStatusError) Error() string {
	// 空错误对象统一返回空字符串，避免日志里出现 `<nil>` 噪音。
	if e == nil {
		return ""
	}
	// 如果服务端返回了完整状态文本，则优先保留原始状态文本。
	if strings.TrimSpace(e.Status) != "" {
		return fmt.Sprintf("watch endpoint returned non-200 status: %s", e.Status)
	}
	// 否则回退到仅输出状态码的错误文本。
	return fmt.Sprintf("watch endpoint returned non-200 status: %d", e.StatusCode)
}

// WatchEventParseError 表示 SSE 事件帧存在结构化载荷解析错误。
type WatchEventParseError struct {
	// EventType 表示解析失败的事件类型。
	EventType string
	// EventId 表示服务端 SSE 事件 ID。
	EventId string
	// Err 表示底层 JSON 解析错误。
	Err error
}

// Error 返回可读错误文本。
func (e *WatchEventParseError) Error() string {
	// 空错误对象统一返回空字符串。
	if e == nil {
		return ""
	}
	// 如果当前坏帧携带了 SSE 事件 ID，则一并带上，便于排障定位。
	if strings.TrimSpace(e.EventId) != "" {
		return fmt.Sprintf("watch event parse failed: type=%s id=%s: %v", e.EventType, e.EventId, e.Err)
	}
	// 否则仅输出事件类型和底层解析错误。
	return fmt.Sprintf("watch event parse failed: type=%s: %v", e.EventType, e.Err)
}

// Unwrap 返回底层解析错误。
func (e *WatchEventParseError) Unwrap() error {
	// 空错误对象时没有可展开的底层错误。
	if e == nil {
		return nil
	}
	// 返回底层 JSON 解析错误，便于 errors.Is / errors.As 继续匹配。
	return e.Err
}

// watchEventPayload 描述 sidecar-agent `/watch` 输出的结构化 SSE 载荷。
type watchEventPayload = wire.WatchEvent

// WatchSource 从代理监听接口读取握手与心跳，并在连接失效时通知调用方。
type WatchSource struct {
	// watchURL 表示本机 sidecar-agent 的 watch 接口地址。
	watchURL string
	// client 表示实际发起长连接请求的 HTTP 客户端。
	client *http.Client
	// reconnectInterval 表示断连后的重连间隔。
	reconnectInterval time.Duration
}

// NewWatchSource 创建一个新的长连接事件源。
func NewWatchSource(watchURL string, reconnectInterval time.Duration) *WatchSource {
	// 对 watch 地址做最小清洗，避免前后空白影响请求。
	cleanWatchURL := strings.TrimSpace(watchURL)
	// 返回一个使用无限读超时的最小客户端，以支持长连接流式读取。
	return &WatchSource{
		// 保存清洗后的 watch 地址，供后续每轮重连直接复用。
		watchURL: cleanWatchURL,
		client: &http.Client{
			// SSE 连接需要持续阻塞读取，因此这里不设置整体超时。
			CheckRedirect: noRedirect,
		},
		// 保存断连后的固定退避间隔。
		reconnectInterval: reconnectInterval,
	}
}

// Subscribe 启动后台重连循环，并把连接状态变化转换成事件流。
func (s *WatchSource) Subscribe(ctx context.Context) (<-chan ConnectionEvent, error) {
	// watch 地址为空时直接返回错误，避免后台空跑。
	if s.watchURL == "" {
		return nil, ErrWatchURLRequired
	}
	// 创建事件输出通道，供 Runner 持续消费。
	events := make(chan ConnectionEvent, 8)
	// 启动后台协程维持长连接与重连逻辑。
	go func() {
		// 协程退出前关闭事件通道，通知上游运行器结束消费。
		defer close(events)
		// 复用一个定时器，避免在重连循环里反复创建 time.After 对象。
		timer := time.NewTimer(0)
		// 首轮不等待，因此立即清掉第一次触发。
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		// 协程退出前释放定时器资源。
		defer timer.Stop()
		for {
			// 若外层上下文已结束，则直接退出重连循环。
			if ctx.Err() != nil {
				return
			}
			// 发起一轮 watch 连接，并把连接结果透传成事件。
			if err := s.watchOnce(ctx, events); err != nil {
				// 只有在上下文未取消时才继续发出断连事件。
				if ctx.Err() == nil {
					select {
					case <-ctx.Done():
						// 如果在派发断连事件前上下文结束，则直接退出即可。
						return
					case events <- ConnectionEvent{
						Type:      ConnectionEventTypeDisconnected,
						Connected: false,
						Err:       err,
					}:
						// 把本轮 watch 失败原因包装成 disconnected 事件交给上游处理。
					}
				}
			}
			// 在后续一次重连前等待固定退避，避免打满本地 agent。
			timer.Reset(s.reconnectInterval)
			select {
			case <-ctx.Done():
				// 等待退避期间如果上下文结束，则不再进入下一轮重连。
				return
			case <-timer.C:
				// 退避结束后进入下一轮 watch 连接尝试。
			}
		}
	}()
	// 返回事件通道给上层运行器。
	return events, nil
}

// watchOnce 建立一轮 watch 连接，并在连接断开前持续阻塞读取。
func (s *WatchSource) watchOnce(ctx context.Context, events chan<- ConnectionEvent) error {
	// 创建带上下文的 GET 请求，确保取消时能及时打断阻塞读取。
	stream, cancel := context.WithCancel(ctx)
	defer cancel()
	// 连续错过三次心跳后放弃停滞的握手或静默连接。
	idle := time.AfterFunc(15*time.Second, cancel)
	defer idle.Stop()
	request, err := http.NewRequestWithContext(stream, http.MethodGet, s.watchURL, nil)
	// URL 非法或请求构造失败时，直接返回错误给上层。
	if err != nil {
		return err
	}
	// 明确告诉服务端当前连接期望接收 SSE。
	request.Header.Set("Accept", "text/event-stream")
	// 发起连接请求。
	response, err := s.client.Do(request)
	// 建连失败时直接返回底层网络错误。
	if err != nil {
		return err
	}
	// 在函数退出时关闭响应体，释放底层连接。
	defer response.Body.Close()
	// 仅允许 200 成功响应进入长连接读取阶段。
	if response.StatusCode != http.StatusOK {
		return &WatchHTTPStatusError{
			StatusCode: response.StatusCode,
			Status:     http.StatusText(response.StatusCode),
		}
	}
	// 只接受事件流，避免把普通 HTTP 响应当作监听事件。
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "text/event-stream" {
		return errors.New("expected SSE stream")
	}
	// 单行和多行拼接后的事件帧均限制为 128 KiB。
	const limit = 128 << 10
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(nil, limit)
	connected := false
	var name string
	var id string
	var lines []string
	size := 0
	flush := func() error {
		if name == "" && len(lines) == 0 {
			return nil
		}
		if (!connected && name != "connected") || (connected && name != "heartbeat") {
			return &WatchEventParseError{Err: errors.New("invalid watch event order")}
		}
		if err := emitWatchEvent(stream, events, name, id, lines); err != nil {
			return err
		}
		connected = true
		idle.Reset(15 * time.Second)
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		size += len(line) + 1
		if size > limit {
			return errors.New("watch frame too large")
		}
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			name = ""
			id = ""
			lines = nil
			size = 0
			continue
		}
		field, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = trimSSEFieldValue(value)
		switch field {
		case "event":
			name = value
		case "id":
			id = value
		case "data":
			lines = append(lines, value)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}
	return ErrWatchStreamClosed
}

// once 建立一次短期会话，不启动自动重连循环。
// 调用方须保持上下文有效，直到最后一条命令完成。
func (s *WatchSource) once(ctx context.Context) (Handshake, error) {
	events := make(chan ConnectionEvent)
	done := make(chan error, 1)
	go func() { done <- s.watchOnce(ctx, events) }()
	select {
	case <-ctx.Done():
		return Handshake{}, ctx.Err()
	case err := <-done:
		return Handshake{}, err
	case event := <-events:
		return event.Handshake, nil
	}
}

// emitWatchEvent 校验事件名和载荷后交给监听回调。
func emitWatchEvent(ctx context.Context, events chan<- ConnectionEvent, name, id string, lines []string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if name == "" && len(lines) == 0 {
		return nil
	}
	payload, err := wire.Decode[watchEventPayload]([]byte(joinDataLines(lines)))
	if err != nil || !payload.Valid(name) {
		return &WatchEventParseError{
			EventType: name,
			EventId:   id,
			Err:       errors.New("invalid watch event"),
		}
	}
	event := ConnectionEvent{
		Type:           name,
		EventId:        id,
		Connected:      name == ConnectionEventTypeConnected,
		Message:        payload.Message,
		Service:        payload.Service,
		Status:         payload.Status,
		LifecycleState: payload.LifecycleState,
		Ready:          payload.Ready,
		GeneratedAt:    &payload.GeneratedAt,
	}
	if payload.Handshake != nil {
		event.Handshake = *payload.Handshake
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case events <- event:
		return nil
	}
}

// trimSSEFieldValue 按 SSE 规则去掉字段值开头的可选空格。
func trimSSEFieldValue(value string) string {
	// SSE 只约定可选去掉一个前导空格，不应吞掉更多内容。
	if strings.HasPrefix(value, " ") {
		return value[1:]
	}
	// 没有可裁剪空格时直接返回原值。
	return value
}

// joinDataLines 按 SSE 约定把多行 data 拼回原始 payload，同时减少单行场景的额外分配。
func joinDataLines(dataLines []string) string {
	switch len(dataLines) {
	case 0:
		// 没有 data 行时返回空字符串。
		return ""
	case 1:
		// 单行 data 直接返回原始内容，避免额外拼接分配。
		return dataLines[0]
	default:
		// 多行 data 按 SSE 规则用换行符合并。
		return strings.Join(dataLines, "\n")
	}
}
