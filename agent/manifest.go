package agent

import (
	"errors"
	"io"
	"os"

	"github.com/fireflycore/go-control-contract/routing"
)

// DefaultCapabilityPath 指定默认的本地能力制品位置。
const DefaultCapabilityPath = "dep/protobuf/gen/capability.json"

// readCapability 一次读取制品并核对部署摘要及节点身份。
func readCapability(path string, n ServiceNode) (routing.Capability, error) {
	f, err := os.Open(path)
	if err != nil {
		return routing.Capability{}, err
	}
	defer f.Close()
	// 限制启动时读取的文件大小，多读一个字节用于识别超限。
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return routing.Capability{}, err
	}
	if len(data) > limit {
		return routing.Capability{}, errors.New("capability exceeds 1 MiB")
	}
	build, err := routing.ParseBuildCapability(data)
	if err != nil {
		return routing.Capability{}, err
	}
	c, err := build.Bind(n.Binding())
	if err != nil {
		return routing.Capability{}, err
	}
	// 同目录的构建摘要无法证明部署身份，必须核对发布方独立提供的摘要。
	raw, err := c.Marshal()
	if err != nil {
		return routing.Capability{}, err
	}
	if routing.Digest(raw) != n.CapabilityDigest {
		return routing.Capability{}, errors.New("bound capability digest mismatch")
	}
	return c, nil
}
