package agent

import (
	"cmp"
	"strings"

	wire "github.com/fireflycore/go-control-contract/agent"
)

// DefaultSidecarAgentConfig 提供本机代理的默认配置，能力摘要由部署方独立下发。
func DefaultSidecarAgentConfig(baseURL string) SidecarAgentConfig {
	return normalizeSidecarAgentConfig(SidecarAgentConfig{BaseURL: baseURL})
}

// normalizeSidecarAgentConfig 在配置副本上补齐默认值，保留部署摘要和业务回调。
func normalizeSidecarAgentConfig(config SidecarAgentConfig) SidecarAgentConfig {
	// 先确定管理地址，再用同一个地址推导默认监听端点。
	config.BaseURL = strings.TrimRight(cmp.Or(strings.TrimSpace(config.BaseURL), DefaultAdminBaseURL), "/")
	config.WatchURL = cmp.Or(strings.TrimSpace(config.WatchURL), config.BaseURL+DefaultWatchPath)
	config.CapabilityPath = cmp.Or(strings.TrimSpace(config.CapabilityPath), DefaultCapabilityPath)

	config.GracePeriod = strings.TrimSpace(config.GracePeriod)
	if config.GracePeriod == "" {
		config.GracePeriod = wire.DefaultDrainGracePeriod.String()
	}
	if config.RequestTimeout <= 0 {
		config.RequestTimeout = DefaultRequestTimeout
	}
	if config.ReconnectInterval <= 0 {
		config.ReconnectInterval = DefaultReconnectInterval
	}
	return config
}
