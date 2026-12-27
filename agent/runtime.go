package agent

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const (
	// ConnectionEventTypeConnected 表示与本机 sidecar-agent 的 watch 流已建立。
	ConnectionEventTypeConnected = "connected"
	// ConnectionEventTypeHeartbeat 表示 watch 流仍然存活，但不要求业务侧执行 register 重放。
	ConnectionEventTypeHeartbeat = "heartbeat"
	// ConnectionEventTypeDisconnected 表示 watch 流已断开，等待后续重连。
	ConnectionEventTypeDisconnected = "disconnected"
)

// ConnectionEvent 描述本机 agent 连接状态变化事件。
type ConnectionEvent struct {
	// 建立连接时取得的本次会话信息。
	Handshake Handshake `json:"-"`
	// Type 表示事件类型，例如 connected、heartbeat、disconnected。
	Type string
	// Connected 表示当前事件是否意味着连接已建立。
	Connected bool
	// EventId 表示服务端 SSE 事件 ID，便于后续排障与协议增强。
	EventId string
	// Message 保存服务端事件说明文本。
	Message string
	// Service 表示当前发出 watch 事件的服务名。
	Service string
	// Status 表示 sidecar 当前运行态摘要，例如 ready、starting、degraded。
	Status string
	// LifecycleState 表示 sidecar 当前生命周期阶段。
	LifecycleState string
	// Ready 表示 sidecar 主链当前是否 ready；nil 表示服务端未提供该信息。
	Ready *bool
	// GeneratedAt 表示该事件在服务端生成的时间。
	GeneratedAt *time.Time
	// Err 保存连接断开或处理失败时的上下文错误。
	Err error
}

// EventSource 抽象本地 agent 连接事件来源。
type EventSource interface {
	// Subscribe 返回一个持续输出连接事件的只读通道。
	Subscribe(ctx context.Context) (<-chan ConnectionEvent, error)
}

// ErrorHandler 在 Runner 内同步处理非致命错误，应及时返回。
// 需要停止 Agent 时应通知外层取消上下文，避免在回调内等待当前 Runner 退出。
type ErrorHandler func(context.Context, error)

// Runner 负责把连接事件转换成 register 重放动作。
type Runner struct {
	// source 提供本机 agent 的连接事件流。
	source EventSource
	// controller 负责把连接恢复事件转换成 register / drain / deregister 逻辑。
	controller *Controller
	// onError 用于统一处理订阅、注册重放等阶段的错误。
	onError ErrorHandler
}

// NewRunner 创建一个新的连接事件驱动运行器。
func NewRunner(source EventSource, controller *Controller, onError ErrorHandler) (*Runner, error) {
	// 对关键依赖做非空校验，避免运行期出现 nil 调用。
	switch {
	case source == nil:
		return nil, errors.New("event source is required")
	case controller == nil:
		return nil, errors.New("controller is required")
	default:
		// 依赖齐备时返回可直接运行的事件驱动器。
		return &Runner{
			// 保存事件源，供后续订阅连接事件。
			source: source,
			// 保存控制器，供后续驱动 register replay。
			controller: controller,
			// 保存错误回调，供非致命错误透传给业务侧。
			onError: onError,
		}, nil
	}
}

// Run 持续消费连接事件，并在连接恢复后自动重放 register。
func (r *Runner) Run(ctx context.Context) error {
	defer r.controller.endSession()
	for {
		stream, cancel := context.WithCancel(ctx)
		err := r.runStream(stream)
		cancel()
		if !apiCode(err, "stale_session") {
			return err
		}
		r.controller.OnDisconnected()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// retryable 判断断流或重放失败后是否可以安全重连。
func retryable(err error) bool {
	if errors.Is(err, ErrStopping) || errors.Is(err, ErrOwnershipChanged) || errors.Is(err, ErrNoSession) {
		return false
	}
	var api *SidecarAPIError
	if errors.As(err, &api) {
		return api.StatusCode == 202 || api.StatusCode >= 500 || api.StatusCode == http.StatusTooManyRequests || api.StatusCode == http.StatusRequestTimeout
	}
	return true
}

// runStream 处理单次监听会话，断开时结束对应的登记权限。
func (r *Runner) runStream(ctx context.Context) error {
	events, err := r.source.Subscribe(ctx)
	if err != nil {
		return err
	}
	var retry <-chan time.Time
	delay := time.Second
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-retry:
			retry = nil
			err = r.controller.Register(ctx)
		case event, ok := <-events:
			if !ok {
				return nil
			}
			r.controller.ObserveEvent(event)
			if event.Type == ConnectionEventTypeHeartbeat {
				continue
			}
			retry = nil
			delay = time.Second
			if !event.Connected || event.Type != ConnectionEventTypeConnected {
				r.controller.OnDisconnected()
				r.controller.RecordError(event.Err)
				if event.Err != nil && r.onError != nil {
					r.onError(ctx, event.Err)
				}
				continue
			}
			err = r.controller.OnConnected(ctx, event.Handshake)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			delay = time.Second
			continue
		}
		if r.onError != nil {
			r.onError(ctx, err)
		}
		if r.controller.Status().Stopping {
			return err
		}
		if apiCode(err, "stale_session") {
			return err
		}
		if retryable(err) {
			retry = time.After(delay)
			delay = min(2*delay, 30*time.Second)
		}
	}
}
