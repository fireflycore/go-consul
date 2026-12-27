package agent

import wire "github.com/fireflycore/go-control-contract/agent"

type (
	// ServiceNode 描述登记所需的完整节点信息。
	ServiceNode = wire.ServiceNode
	// Handshake 绑定当前代理运行轮次和监听会话。
	Handshake = wire.Handshake
	// Receipt 描述代理已确认的实例状态及归属。
	Receipt = wire.LocalService
	// NodeKey 由应用和实例标识共同定位登记。
	NodeKey = wire.NodeKey
	// DrainRequest 指定待摘流实例、代次和宽限期。
	DrainRequest = wire.DrainRequest
	// DeregisterRequest 指定待注销实例及代次。
	DeregisterRequest = wire.DeregisterRequest
)
