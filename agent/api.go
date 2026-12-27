package agent

import (
	"context"
	"errors"

	wire "github.com/fireflycore/go-control-contract/agent"
)

// Client 定义 SDK 与本机代理之间的登记和下线操作。
type Client interface {
	// Register 按当前握手登记完整节点。
	Register(context.Context, Handshake, ServiceNode) (Receipt, error)
	// Ownership 查询当前实例的接管代次和状态。
	Ownership(context.Context, Handshake, NodeKey) (Receipt, error)
	// Drain 对指定代次发起摘流。
	Drain(context.Context, Handshake, DrainRequest) (Receipt, error)
	// Deregister 对指定代次发起注销。
	Deregister(context.Context, Handshake, DeregisterRequest) (Receipt, error)
}

// ApiClient 按管理协议构造命令并校验回执。
type ApiClient struct {
	// 负责发送管理请求的本机客户端。
	client *HttpClient
}

// NewApiClient 绑定发送管理命令的 HTTP 客户端。
func NewApiClient(client *HttpClient) *ApiClient { return &ApiClient{client: client} }

// header 从当前握手提取协议版本和会话标识。
func header(h Handshake) wire.Header {
	return wire.Header{
		Version: wire.Version,
		Session: h.Session,
	}
}

// Register 提交登记并核对实例身份。
func (c *ApiClient) Register(ctx context.Context, h Handshake, n ServiceNode) (Receipt, error) {
	if err := n.Validate(); err != nil {
		return Receipt{}, err
	}
	s, err := c.send(ctx, "/register", wire.RegisterCommand{
		Header:      header(h),
		ServiceNode: n,
	}, h, n.Key(), 0)
	if err == nil && !s.Node.Equal(n) {
		return Receipt{}, ErrOwnershipChanged
	}
	return s, err
}

// Ownership 读取当前代理持有的实例状态。
func (c *ApiClient) Ownership(ctx context.Context, h Handshake, k NodeKey) (Receipt, error) {
	if err := k.Validate(); err != nil {
		return Receipt{}, err
	}
	return c.send(ctx, "/ownership", wire.OwnershipCommand{
		Header:  header(h),
		NodeKey: k,
	}, h, k, 0)
}

// Drain 发送绑定代次的摘流请求。
func (c *ApiClient) Drain(ctx context.Context, h Handshake, d DrainRequest) (Receipt, error) {
	if err := d.Validate(); err != nil {
		return Receipt{}, err
	}
	return c.send(ctx, "/drain", wire.DrainCommand{
		Header:       header(h),
		DrainRequest: d,
	}, h, d.Key(), d.SlotGeneration)
}

// Deregister 发送绑定代次的注销请求。
func (c *ApiClient) Deregister(ctx context.Context, h Handshake, d DeregisterRequest) (Receipt, error) {
	if err := d.Validate(); err != nil {
		return Receipt{}, err
	}
	return c.send(ctx, "/deregister", wire.DeregisterCommand{
		Header:            header(h),
		DeregisterRequest: d,
	}, h, d.Key(), d.SlotGeneration)
}

// send 核对响应所属的代理进程、实例和代次。
func (c *ApiClient) send(ctx context.Context, path string, cmd any, h Handshake, key NodeKey, generation uint64) (Receipt, error) {
	if !h.Valid() {
		return Receipt{}, errors.New("valid watch handshake required")
	}
	out, err := c.client.post(ctx, path, cmd)
	if err != nil && !apiCode(err, "offline_pending") {
		return Receipt{}, err
	}
	if out.AgentId != h.AgentId || out.AgentRunId != h.AgentRunId || out.Key() != key || (generation != 0 && generation != out.SlotGeneration) {
		return Receipt{}, ErrOwnershipChanged
	}
	return out, err
}
