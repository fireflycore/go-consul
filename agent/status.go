package agent

import wire "github.com/fireflycore/go-control-contract/agent"

// Status 保存本机代理的生效配置和最近一次登记、监听及下线状态。
type Status struct {
	// BaseURL 是 Agent 向本机代理发送管理命令的地址。
	BaseURL string
	// GracePeriod 是 Agent 发起摘流时使用的宽限期。
	GracePeriod string
	// CapabilityDigest 是登记节点绑定服务身份后的能力摘要。
	CapabilityDigest string

	// AgentId 是最近一次握手确认的本机代理标识。
	AgentId string
	// 当前接管代理的启动轮次。
	AgentRunId string
	// 本次实例登记获得的槽位代次。
	SlotGeneration uint64
	// 代理最后确认的实例生命周期状态。
	State wire.ServiceState
	// 最近一次接管租约的确认结果。
	LeaseStatus wire.LeaseStatus
	// 本机已经接受的下线动作。
	OfflineAction wire.OfflineAction
	// 远端是否确认对应的下线操作。
	RemoteConfirmed bool
	// 是否已停止自动登记。
	Stopping bool
	// 代理报告的实例隔离原因。
	IsolationReason string

	// Connected 表示当前是否与本机 sidecar-agent 保持连接。
	Connected bool
	// Registered 表示已在当前连接确认 Serving 或 Isolated，不能据此判断流量可达。
	Registered bool
	// LastServiceName 是用于登记的服务名，首次登记前已可读取。
	LastServiceName string
	// LastServicePort 是用于登记的实例监听端口。
	LastServicePort int
	// LastEventType 表示最近一次收到的 watch 事件类型。
	LastEventType string
	// LastEventId 表示最近一次收到的 SSE 事件 ID。
	LastEventId string
	// LastEventAt 表示最近一次事件的观测时间。
	LastEventAt string
	// LastConnectedAt 表示最近一次成功建立或恢复连接的时间。
	LastConnectedAt string
	// LastDisconnectedAt 表示最近一次断连的时间。
	LastDisconnectedAt string
	// DisconnectCount 表示运行期间累计收到的断连次数。
	DisconnectCount int
	// RegisterReplayCount 表示累计成功重放 register 的次数。
	RegisterReplayCount int
	// RegisterReplayFailureCount 表示累计 register 重放失败次数。
	RegisterReplayFailureCount int
	// LastErrorKind 表示最近一次错误的分类。
	LastErrorKind string
	// LastError 表示最近一次错误文本。
	LastError string
	// LastErrorAt 表示最近一次错误发生时间。
	LastErrorAt string
}

// RegistrationReady 只表示最近一次登记成功且仍连接。心跳不证明当前健康或代理已完成投递。
func (s Status) RegistrationReady() bool {
	return s.Connected && s.Registered && !s.Stopping && s.SlotGeneration > 0 &&
		s.State == wire.StateServing && s.LeaseStatus == wire.LeaseConfirmed
}
