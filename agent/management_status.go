package agent

// ManagementStatus 是 /ready 和 /info 共用的状态视图，按排查顺序输出字段。
// 登记和租约取自最近一次回执，心跳只更新监听事件。
type ManagementStatus struct {
	// Connected 表示 SDK 与本机代理的监听连接是否仍然有效。
	Connected bool `json:"connected"`
	// Registered 表示当前连接已确认实例登记，处于隔离状态的实例也可能为真。
	Registered bool `json:"registered"`
	// State 是本机代理最近确认的实例状态。
	State string `json:"state"`
	// LeaseStatus 是最近一次租约操作的结果，不能代表 Consul 实时健康状态。
	LeaseStatus string `json:"lease_status"`
	// IsolationReason 记录代理隔离当前实例的原因。
	IsolationReason string `json:"isolation_reason"`

	// AgentRunId 标识本机代理的本次启动，代理重启后会改变。
	AgentRunId string `json:"agent_run_id"`
	// SlotGeneration 标识本轮代理接管该实例的代次，零表示尚未确认。
	SlotGeneration uint64 `json:"slot_generation"`
	// LastServiceName 是 SDK 用于登记的服务名，首次登记前已可读取。
	LastServiceName string `json:"last_service_name"`
	// LastServicePort 是登记时使用的实例监听端口，对应 server_port。
	LastServicePort int `json:"last_service_port"`
	// CapabilityDigest 是部署方下发的服务能力摘要，已绑定服务身份。
	CapabilityDigest string `json:"capability_digest"`

	// Stopping 表示 SDK 已停止自动登记，断线重连后也不会再次登记。
	Stopping bool `json:"stopping"`
	// OfflineAction 是本机代理已受理的下线动作，取值为 drain、deregister 或空。
	OfflineAction string `json:"offline_action"`
	// RemoteConfirmed 表示 Consul 已确认该动作，不能据此判断所有代理已停止投递。
	RemoteConfirmed bool `json:"remote_confirmed"`
	// GracePeriod 是请求摘流时使用的宽限期，与本地 gRPC 排空时限独立。
	GracePeriod string `json:"grace_period"`

	// BaseURL 是 SDK 向本机代理发送登记和下线请求的管理地址。
	BaseURL string `json:"base_url"`
	// LastConnectedAt 是最近一次建立或恢复监听连接的时间。
	LastConnectedAt string `json:"last_connected_at"`
	// LastDisconnectedAt 是最近一次监听连接断开的时间。
	LastDisconnectedAt string `json:"last_disconnected_at"`
	// DisconnectCount 是本次服务运行期间累计观测到的断连次数。
	DisconnectCount int `json:"disconnect_count"`

	// LastEventType 是最近一次监听事件的类型，包含心跳事件。
	LastEventType string `json:"last_event_type"`
	// LastEventId 是最近一次 SSE 事件的标识。
	LastEventId string `json:"last_event_id"`
	// LastEventAt 优先取事件生成时间，缺失时取 SDK 收到事件的时间。
	LastEventAt string `json:"last_event_at"`

	// RegisterReplayCount 是累计登记成功次数，包含首次登记和重连重放。
	RegisterReplayCount int `json:"register_replay_count"`
	// RegisterReplayFailureCount 是累计登记失败次数，重试成功后仍保留。
	RegisterReplayFailureCount int `json:"register_replay_failure_count"`

	// LastErrorKind 是最近一次错误的分类，便于区分监听、登记或管理接口故障。
	LastErrorKind string `json:"last_error_kind"`
	// LastError 是最近一次错误的描述，登记成功后与分类和时间一并清空。
	LastError string `json:"last_error"`
	// LastErrorAt 是 SDK 记录该错误的时间。
	LastErrorAt string `json:"last_error_at"`
}

// ManagementView 从当前快照选取管理端口公开的字段，不包含 AgentId。
func (s Status) ManagementView() ManagementStatus {
	return ManagementStatus{
		// 当前连接和登记状态。
		Connected:       s.Connected,
		Registered:      s.Registered,
		State:           string(s.State),
		LeaseStatus:     string(s.LeaseStatus),
		IsolationReason: s.IsolationReason,

		// 接管实例和构建能力。
		AgentRunId:       s.AgentRunId,
		SlotGeneration:   s.SlotGeneration,
		LastServiceName:  s.LastServiceName,
		LastServicePort:  s.LastServicePort,
		CapabilityDigest: s.CapabilityDigest,

		// 摘流与注销进度。
		Stopping:        s.Stopping,
		OfflineAction:   string(s.OfflineAction),
		RemoteConfirmed: s.RemoteConfirmed,
		GracePeriod:     s.GracePeriod,

		// 管理地址和连接记录。
		BaseURL:            s.BaseURL,
		LastConnectedAt:    s.LastConnectedAt,
		LastDisconnectedAt: s.LastDisconnectedAt,
		DisconnectCount:    s.DisconnectCount,

		// 最近的监听事件。
		LastEventType: s.LastEventType,
		LastEventId:   s.LastEventId,
		LastEventAt:   s.LastEventAt,

		// 登记和重放统计。
		RegisterReplayCount:        s.RegisterReplayCount,
		RegisterReplayFailureCount: s.RegisterReplayFailureCount,

		// 最近一次错误。
		LastErrorKind: s.LastErrorKind,
		LastError:     s.LastError,
		LastErrorAt:   s.LastErrorAt,
	}
}
