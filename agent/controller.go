package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	wire "github.com/fireflycore/go-control-contract/agent"
)

var (
	// ErrStopping 表示已经停止自动重放。
	ErrStopping = errors.New("automatic registration stopped")
	// ErrOwnershipChanged 表示当前接管者或代次发生变化。
	ErrOwnershipChanged = errors.New("sidecar ownership changed")
	// ErrNoSession 表示尚未建立有效的监听会话。
	ErrNoSession = errors.New("active watch session required")
)

// Controller 通过 op 串行执行命令，mu 单独保护状态，网络阻塞时仍可读取状态。
type Controller struct {
	// 发送本机命令的协议客户端。
	client Client
	// 启动时复制的节点，重放时保持内容不变。
	node ServiceNode
	// 串行执行握手、登记和下线命令。
	op sync.Mutex
	// 当前连接签发的握手，断开后失效。
	hello Handshake
	// 本轮是否发起过可能已被受理的登记。
	attempted bool
	// 前次写入结果不确定，重试前先查询归属。
	uncertain bool
	// 保护运行状态，网络调用期间不持有。
	mu sync.RWMutex
	// 最近一次可供调用方读取的登记状态。
	status Status
}

// NewController 校验并复制初始节点，防止调用方后续修改。
func NewController(client Client, node *ServiceNode) (*Controller, error) {
	if client == nil {
		return nil, errors.New("agent client is required")
	}
	if node == nil {
		return nil, errors.New("service node is required")
	}
	if err := node.Validate(); err != nil {
		return nil, err
	}
	return &Controller{
		client: client,
		node:   node.Clone(),
		status: Status{
			LastServiceName:  node.Service.Name,
			LastServicePort:  int(node.ServerPort),
			CapabilityDigest: node.CapabilityDigest,
		},
	}, nil
}

// OnConnected 核对代理身份，在进程换代时清除旧归属后重放。
func (c *Controller) OnConnected(ctx context.Context, h Handshake) error {
	c.op.Lock()
	defer c.op.Unlock()
	if c.Status().Stopping {
		return ErrStopping
	}
	if !h.Valid() {
		c.release()
		return ErrNoSession
	}
	old := c.Status()
	if old.AgentId != "" && h.AgentId != old.AgentId {
		// 代理身份变化后终止自动登记，不能让后续连接恢复旧实例。
		c.stopReplay()
		c.release()
		c.RecordError(ErrOwnershipChanged)
		return ErrOwnershipChanged
	}
	c.mu.Lock()
	if old.AgentRunId != h.AgentRunId {
		c.attempted = false
		c.uncertain = false
		c.status.AgentId = h.AgentId
		c.status.AgentRunId = h.AgentRunId
		c.status.SlotGeneration = 0
		c.status.State = wire.StateInit
		c.status.LeaseStatus = ""
		c.status.OfflineAction = ""
		c.status.RemoteConfirmed = false
		c.status.IsolationReason = ""
	}
	c.hello = h
	c.status.Connected = true
	c.status.Registered = false
	c.status.LastConnectedAt = formatStatusTime(time.Now())
	c.mu.Unlock()
	return c.register(ctx)
}

// Register 在当前有效会话中串行提交登记。
func (c *Controller) Register(ctx context.Context) error {
	c.op.Lock()
	defer c.op.Unlock()
	return c.register(ctx)
}

// register 按错误类型决定是否停止重放，并记录本次结果。
func (c *Controller) register(ctx context.Context) error {
	if c.Status().Stopping {
		return ErrStopping
	}
	if !c.hello.Valid() {
		return ErrNoSession
	}
	err := c.replay(ctx)
	// 明确拒绝后，即使后续查询发现同名实例，也不能认定本次登记成功。
	// 没有归属证据就不能执行清理操作。
	if err != nil && !errors.Is(err, ErrStopping) && !apiCode(err, "stale_session") && !retryable(err) {
		c.attempted = false
		c.stopReplay()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		wrapped := &RegisterReplayError{
			ServiceName: c.node.Service.Name,
			ServicePort: int(c.node.ServerPort),
			Err:         err,
		}
		c.status.RegisterReplayFailureCount++
		c.status.Registered = false
		c.recordErrorLocked(wrapped, time.Now())
		return wrapped
	}
	c.status.Registered = !c.status.Stopping
	c.status.RegisterReplayCount++
	c.status.LastErrorKind = ""
	c.status.LastError = ""
	c.status.LastErrorAt = ""
	return nil
}

// replay 结果不确定时先确认归属，避免重复接管。
func (c *Controller) replay(ctx context.Context) error {
	h := c.hello
	if c.uncertain {
		s, err := c.client.Ownership(ctx, h, c.node.Key())
		switch {
		case err == nil:
			if err = c.accept(h, s); err != nil {
				return err
			}
			switch s.State {
			case wire.StateDraining, wire.StateDeregistered:
				c.stopReplay()
				return ErrStopping
			case wire.StateIsolated, wire.StateServing:
				if s.LeaseStatus != wire.LeaseUnknown {
					c.uncertain = false
					return nil
				}
			}
		case !apiCode(err, "service_not_found"):
			return err
		case c.Status().SlotGeneration != 0:
			return ErrOwnershipChanged
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.Status().Stopping {
		return ErrStopping
	}
	wasAttempted := c.attempted
	c.attempted = true
	c.uncertain = true
	s, err := c.client.Register(ctx, h, c.node.Clone())
	if err != nil {
		if apiCode(err, "stale_session") {
			c.attempted = wasAttempted
			c.uncertain = wasAttempted
		}
		return err
	}
	if !s.ValidFor("/register", "registered") && !s.ValidFor("/register", "isolated") {
		return ErrInvalidReceipt
	}
	if err = c.accept(h, s); err != nil {
		return err
	}
	c.uncertain = false
	return nil
}

// accept 只接受与本轮握手、节点及已知代次一致的回执。
func (c *Controller) accept(h Handshake, s Receipt) error {
	if !s.ValidState() {
		return ErrInvalidReceipt
	}
	if s.AgentId != h.AgentId || s.AgentRunId != h.AgentRunId || s.Node.App.Id != c.node.App.Id || s.Node.App.InstanceId != c.node.App.InstanceId ||
		(s.State != wire.StateDeregistered && !s.Node.Equal(c.node)) {
		return ErrOwnershipChanged
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.status.AgentRunId != s.AgentRunId || c.status.AgentId != s.AgentId || (c.status.SlotGeneration != 0 && c.status.SlotGeneration != s.SlotGeneration) {
		return ErrOwnershipChanged
	}
	c.status.SlotGeneration = s.SlotGeneration
	c.status.State = s.State
	c.status.LeaseStatus = s.LeaseStatus
	c.status.OfflineAction = s.OfflineAction
	c.status.RemoteConfirmed = s.RemoteConfirmed
	c.status.IsolationReason = ""
	if s.State == wire.StateIsolated {
		c.status.IsolationReason = strings.ReplaceAll(s.Health.IsolationReason, h.SessionId, "[redacted]")
	}
	return nil
}

// release 释放当前连接的握手及在线标记。
func (c *Controller) release() {
	c.hello = Handshake{}
	c.mu.Lock()
	c.status.Connected = false
	c.status.Registered = false
	c.mu.Unlock()
}

// endSession 串行结束当前会话，避免与在途命令交错。
func (c *Controller) endSession() {
	c.op.Lock()
	defer c.op.Unlock()
	c.release()
}

// OnDisconnected 将监听断开反映到可观测状态。
func (c *Controller) OnDisconnected() {
	c.op.Lock()
	defer c.op.Unlock()
	c.release()
	c.mu.Lock()
	c.status.DisconnectCount++
	c.status.LastDisconnectedAt = formatStatusTime(time.Now())
	c.mu.Unlock()
}

// stopReplay 阻止下线或明确拒绝后的自动登记。
func (c *Controller) stopReplay() {
	c.mu.Lock()
	c.status.Stopping = true
	c.status.Registered = false
	c.mu.Unlock()
}

// Drain 按已确认的接管代次请求摘流。
func (c *Controller) Drain(ctx context.Context, grace string) error {
	return c.offline(ctx, nil, wire.DrainAction, grace)
}

// Deregister 按已确认的接管代次请求注销。
func (c *Controller) Deregister(ctx context.Context) error {
	return c.offline(ctx, nil, wire.DeregisterAction, "")
}

// 取消后原有 SSE 会话不能继续授权清理操作。
// 临时重连只允许确认原有代理进程、节点和代次。
func (c *Controller) offline(ctx context.Context, source *WatchSource, action wire.OfflineAction, grace string) error {
	c.stopReplay()
	c.op.Lock()
	defer c.op.Unlock()
	prior := c.Status()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.attempted || prior.State == wire.StateDeregistered {
		return nil
	}
	h := c.hello
	if source != nil {
		var err error
		sessionCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		h, err = source.once(sessionCtx)
		if err != nil {
			return err
		}
	}
	if !h.Valid() {
		return ErrNoSession
	}
	if prior.AgentId != h.AgentId || prior.AgentRunId != h.AgentRunId {
		return ErrOwnershipChanged
	}
	// 即使归属丢失或写入结果未知，清理阶段也禁止重新注册。
	var last error
	for i := 0; i < 4; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(last, ctx.Err())
			case <-time.After((50 * time.Millisecond) << (i - 1)):
			}
		}
		s, err := c.client.Ownership(ctx, h, c.node.Key())
		if err != nil {
			if retryable(err) {
				last = err
				continue
			}
			return err
		}
		if err = c.accept(h, s); err != nil {
			return err
		}
		if s.State == wire.StateDeregistered || (s.OfflineAction == action && s.RemoteConfirmed) {
			return nil
		}
		if action == wire.DrainAction {
			if s.OfflineAction == wire.DeregisterAction {
				return ErrStopping
			}
			s, err = c.client.Drain(ctx, h, s.BuildDrainRequest(grace))
		} else {
			s, err = c.client.Deregister(ctx, h, s.BuildDeregisterRequest())
		}
		if err == nil || apiCode(err, "offline_pending") {
			if apiCode(err, "offline_pending") && !s.ValidFor("/"+string(action), "offline_pending") {
				return ErrInvalidReceipt
			}

			if err2 := c.accept(h, s); err2 != nil {
				return err2
			}
			if err == nil {
				if !s.RemoteConfirmed || (s.State != wire.StateDeregistered && s.OfflineAction != action) {
					return ErrInvalidReceipt
				}
				return nil
			}
		} else if !retryable(err) {
			return err
		}
		last = err
	}
	return last
}

// Status 返回当前登记和重放状态的独立副本。
func (c *Controller) Status() Status {
	// 读取状态时使用读锁，避免暴露中间态。
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.status
}

// ObserveEvent 记录最近一次收到的 watch 事件，供业务侧调试恢复链路使用。
func (c *Controller) ObserveEvent(event ConnectionEvent) {
	// 写锁保护最近事件观测结果，避免读取方看到半更新状态。
	c.mu.Lock()
	// 在函数退出前释放锁。
	defer c.mu.Unlock()
	// 默认使用本地观测时间作为事件时间。
	observedAt := time.Now().UTC()
	if event.GeneratedAt != nil {
		// 如果服务端携带生成时间，则优先使用服务端时间对齐时序。
		observedAt = event.GeneratedAt.UTC()
	}
	// 记录最近一次收到的事件类型。
	c.status.LastEventType = event.Type
	// 记录最近一次收到的 SSE 事件 ID。
	c.status.LastEventId = event.EventId
	// 记录最近一次事件的观测时间。
	c.status.LastEventAt = formatStatusTime(observedAt)
	if event.Type == ConnectionEventTypeHeartbeat {
		return
	}
	if event.Type == ConnectionEventTypeConnected || event.Connected {
		// 对 connected 事件补记最近一次连接成功时间。
		c.status.LastConnectedAt = formatStatusTime(observedAt)
	}
	if event.Type == ConnectionEventTypeDisconnected || !event.Connected {
		// 对 disconnected 事件补记最近一次断连时间。
		c.status.LastDisconnectedAt = formatStatusTime(observedAt)
	}
}

// RecordError 把最近一次运行错误写入状态快照。
func (c *Controller) RecordError(err error) {
	// 空错误不需要写入状态，直接返回即可。
	if err == nil {
		return
	}
	// 写锁保护最近错误快照，避免并发读写冲突。
	c.mu.Lock()
	// 在函数退出前统一释放锁。
	defer c.mu.Unlock()
	// 使用当前时间记录最近一次错误发生时刻。
	c.recordErrorLocked(err, time.Now().UTC())
}

// recordErrorLocked 在已持有写锁前提下写入最近错误快照。
func (c *Controller) recordErrorLocked(err error, observedAt time.Time) {
	// 先把错误归类成稳定的状态标签，方便文档和监控统一口径。
	c.status.LastErrorKind = classifyStatusError(err)
	// 再记录错误文本，便于在不解包错误的情况下直接排障。
	c.status.LastError = err.Error()
	// 最后记录错误发生时间，便于和连接事件时间对齐。
	c.status.LastErrorAt = formatStatusTime(observedAt)
}

// classifyStatusError 把运行时错误映射为稳定的状态分类。
func classifyStatusError(err error) string {
	switch {
	case err == nil:
		// 没有错误时返回空分类，表示当前无需展示错误标签。
		return ""
	case errors.Is(err, ErrWatchStreamClosed):
		// 已识别的 stream closed 错误单独归类，方便区分正常断流与协议异常。
		return "watch_stream_closed"
	}
	// 先识别非 200 响应这类连接前阶段错误。
	var statusErr *WatchHTTPStatusError
	if errors.As(err, &statusErr) {
		return "watch_http_status"
	}
	// 再识别结构化事件解析失败这类协议层错误。
	var parseErr *WatchEventParseError
	if errors.As(err, &parseErr) {
		return "watch_event_parse"
	}
	// register replay 失败需要保留独立分类，便于和 watch 错误区分。
	var replayErr *RegisterReplayError
	if errors.As(err, &replayErr) {
		return "register_replay"
	}
	// sidecar 管理接口返回稳定错误码时保留专门分类，方便排查请求模型或状态码问题。
	var apiErr *SidecarAPIError
	if errors.As(err, &apiErr) {
		return "sidecar_api"
	}
	// 其余错误统一归到通用运行时错误类别。
	return "runtime_error"
}

// formatStatusTime 统一把时间格式化成状态快照使用的 RFC3339Nano 字符串。
func formatStatusTime(value time.Time) string {
	// 零值时间统一返回空字符串，避免状态快照出现误导性时间戳。
	if value.IsZero() {
		return ""
	}
	// 统一转换为 UTC，确保不同节点日志对齐。
	return value.UTC().Format(time.RFC3339Nano)
}
