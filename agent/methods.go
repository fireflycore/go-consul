package agent

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/fireflycore/go-control-contract/manifest"
	"github.com/fireflycore/go-control-contract/routing"
	"google.golang.org/grpc"
	health "google.golang.org/grpc/health/grpc_health_v1"
)

// RegisterGRPC 在服务注册完成、开始监听之前冻结本进程的 RPC。重连时重放同一份登记。
func (a *Agent) RegisterGRPC(services map[string]grpc.ServiceInfo) error {
	var methods []routing.RPC
	var routes []routing.HTTPRoute
	for service, info := range services {
		for _, m := range info.Methods {
			path := "/" + service + "/" + m.Name
			switch path {
			case health.Health_Check_FullMethodName, health.Health_List_FullMethodName, health.Health_Watch_FullMethodName:
				continue
			}
			item, ok := manifest.Lookup(path)
			if !ok || item.ClientStream != m.IsClientStream || item.ServerStream != m.IsServerStream {
				return fmt.Errorf("missing or inconsistent generated manifest for %s, run buf generate with protoc-gen-gateway-manifest", path)
			}
			methods = append(methods, item.RPC)
			routes = append(routes, item.HTTP...)
		}
	}
	slices.SortFunc(methods, func(a, b routing.RPC) int { return strings.Compare(a.Path, b.Path) })
	routing.SortHTTP(routes)
	if err := routing.ValidateManifest(methods, routes); err != nil {
		return err
	}
	a.runMu.Lock()
	defer a.runMu.Unlock()
	if a.runDone != nil || a.stopping {
		return errors.New("cannot change RPCs after agent start")
	}
	// 只有健康检查的进程没有业务目标，空集合不能覆盖先前冻结的方法。
	if len(methods) == 0 {
		if a.Node != nil && len(a.Node.Methods) > 0 {
			return errors.New("registered RPCs disappeared")
		}
		return nil
	}
	a.Controller.op.Lock()
	defer a.Controller.op.Unlock()
	if a.Controller.attempted || a.Controller.node.Protocol != "grpc" {
		return errors.New("cannot change registration")
	}
	a.Controller.node.Methods = methods
	a.Controller.node.HTTPRoutes = routes
	a.Node.HTTPRoutes = slices.Clone(routes)
	a.Node.Methods = slices.Clone(methods)
	return nil
}
