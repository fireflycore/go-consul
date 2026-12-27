package agent

import (
	"errors"
	"time"

	wire "github.com/fireflycore/go-control-contract/agent"
	"github.com/fireflycore/go-control-contract/routing"
	"github.com/fireflycore/go-micro/app"
	"github.com/fireflycore/go-micro/kernel"
	"github.com/fireflycore/go-micro/service"
)

// SidecarAgentConfig 描述业务服务接入本机 sidecar-agent 时需要的运行配置。
type SidecarAgentConfig struct {
	// BaseURL 表示 sidecar-agent 基础 URL。
	BaseURL string `json:"base_url"`
	// WatchURL 表示 sidecar-agent 的 SSE watch 地址；为空时由 BaseURL 自动推导。
	WatchURL string `json:"watch_url"`
	// GracePeriod 是发给本机代理的摘流宽限期，留空时使用协议默认值 20 秒。
	GracePeriod string `json:"grace_period"`
	// RequestTimeout 表示 register、drain、deregister 的请求超时。
	RequestTimeout time.Duration `json:"request_timeout"`
	// ReconnectInterval 表示 watch 断开后的重连间隔。
	ReconnectInterval time.Duration `json:"reconnect_interval"`
	// 随服务构建交付的本地能力文件路径。
	CapabilityPath string `json:"capability_path"`
	// CapabilityDigest 由部署独立下发，校验构建能力与服务身份绑定后的规范字节。
	CapabilityDigest string `json:"capability_digest"`
	// OnError 用于统一处理 watch 与 register 重放过程中的异步错误。
	OnError ErrorHandler `json:"-"`
	// Serve 表示业务服务真正的阻塞运行入口；为空时仅运行 agent watch/replay 主链。
	Serve ServeFunc `json:"-"`
	// Shutdown 表示业务服务优雅关闭入口；可为空。
	Shutdown ShutdownFunc `json:"-"`
}

// ServiceOptions 描述业务服务自身的原始输入配置。
type ServiceOptions struct {
	// App 应用配置
	App app.Config `json:"app"`
	// Kernel 内核配置
	Kernel kernel.Config `json:"kernel"`
	// Service 服务配置
	Service service.Config `json:"service"`

	// Protocol 表示业务协议, grpc / http。
	Protocol string `json:"protocol"`
	// ServerPort 服务端口
	ServerPort uint `json:"server_port"`
	// ManagedPort 管理端口
	ManagedPort uint `json:"managed_port"`
	// 当前实例覆盖的主动探测参数。
	HealthCheck wire.HealthCheckConfig `json:"health_check"`
}

// registrationService 将框架的服务配置映射为登记协议，仅权重随实例变化。
func registrationService(cfg service.Config) wire.Service {
	return wire.Service{
		ServiceIdentity: routing.ServiceIdentity{
			Name:          cfg.Name,
			Type:          cfg.Type,
			Namespace:     cfg.Namespace,
			ClusterDomain: cfg.ClusterDomain,
			Port:          cfg.Port,
		},
		Weight: cfg.Weight,
	}
}

// NewServiceNode 从同一份已验证的能力文件构造节点和方法列表，重连时复用进程身份。
func NewServiceNode(o *ServiceOptions, path, digest string) (*ServiceNode, []string, error) {
	if o == nil {
		return nil, nil, errors.New("service options are required")
	}
	svc := registrationService(o.Service)
	n := ServiceNode{
		App: wire.Application{
			Id:         o.App.Id,
			InstanceId: o.App.InstanceId,
			Name:       o.App.Name,
			Env:        o.App.Env,
			Version:    o.App.Version,
		},
		Kernel: wire.Kernel{
			Language: o.Kernel.Language,
			Version:  o.Kernel.Version,
		},
		Service:          svc,
		HealthCheck:      o.HealthCheck,
		Protocol:         o.Protocol,
		ServerPort:       o.ServerPort,
		ManagedPort:      o.ManagedPort,
		RunDate:          time.Now().UTC().Format(time.RFC3339Nano),
		DNS:              svc.DNS(),
		CapabilityDigest: digest,
	}
	n = n.Clone()
	if err := n.Validate(); err != nil {
		return nil, nil, err
	}
	capability, err := readCapability(path, n)
	if err != nil {
		return nil, nil, err
	}
	methods := make([]string, len(capability.Methods))
	for i, m := range capability.Methods {
		methods[i] = m.FullMethod
	}
	return &n, methods, nil
}
