package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	wire "github.com/fireflycore/go-control-contract/agent"
)

// ServeFunc 抽象业务服务真正的阻塞运行入口。
type ServeFunc func(context.Context) error

// ShutdownFunc 抽象业务服务优雅关闭入口。
type ShutdownFunc func(context.Context) error

// Agent 是 go-consul/agent 对外唯一主入口，负责组装 watch/replay、注册摘流注销与可选的业务服务托管逻辑。
type Agent struct {
	// Node 保存当前业务服务构造出的固定 ServiceNode。
	Node *ServiceNode
	// Client 保存和 sidecar 管理接口交互的 API client。
	Client *ApiClient
	// Source 保存 sidecar watch 事件源。
	Source *WatchSource
	// Controller 保存基于固定节点的控制器。
	Controller *Controller
	// Runner 保存事件驱动运行器。
	Runner *Runner

	// 从已核验制品取得的业务方法集合。
	businessMethods []string
	// baseURL 是创建管理客户端时使用的地址。
	baseURL string
	// gracePeriod 是本次运行的摘流宽限期，可在启动前通过 ConfigureRun 覆盖。
	gracePeriod string
	// 单次本机管理命令的超时。
	requestTimeout time.Duration
	// serve 保存业务服务自己的阻塞运行入口。
	serve ServeFunc
	// shutdown 保存业务服务自己的优雅关闭入口。
	shutdown ShutdownFunc

	// runMu 保护启动、停止和摘流宽限期的读写。
	runMu sync.Mutex
	// 取消当前运行循环。
	runCancel context.CancelFunc
	// 本轮运行和收尾完成时关闭。
	runDone chan struct{}
	// 阻止退出期间重新启动或重放登记。
	stopping bool
	// errors 保存后台运行过程中产生的异步错误。
	errors chan error
}

// New 使用 ServiceOptions 与 SidecarAgentConfig 组装一个可直接运行的 agent 主对象。
func New(serviceOptions *ServiceOptions, config SidecarAgentConfig) (*Agent, error) {
	// 没有业务服务配置时无法继续组装 Agent。
	if serviceOptions == nil {
		return nil, errors.New("service options are required")
	}

	config = normalizeSidecarAgentConfig(config)
	if _, err := (DrainRequest{GracePeriod: config.GracePeriod}).GracePeriodDuration(); err != nil {
		return nil, err
	}
	if err := validateEndpoints(config); err != nil {
		return nil, err
	}
	node, methods, err := NewServiceNode(serviceOptions, config.CapabilityPath, config.CapabilityDigest)
	if err != nil {
		return nil, err
	}
	httpClient := NewHttpClient(config.BaseURL, config.RequestTimeout)
	apiClient := NewApiClient(httpClient)
	source := NewWatchSource(config.WatchURL, config.ReconnectInterval)
	controller, err := NewController(apiClient, node)
	if err != nil {
		return nil, err
	}
	runner, err := NewRunner(source, controller, config.OnError)
	if err != nil {
		return nil, err
	}

	return &Agent{
		Node:            node,
		Client:          apiClient,
		Source:          source,
		Controller:      controller,
		Runner:          runner,
		businessMethods: methods,
		baseURL:         httpClient.baseURL,
		gracePeriod:     config.GracePeriod,
		requestTimeout:  config.RequestTimeout,
		serve:           config.Serve,
		shutdown:        config.Shutdown,
		errors:          make(chan error, 1),
	}, nil
}

// ConfigureRun 在启动前补充业务回调和摘流宽限期，空字段保留原配置。
func (a *Agent) ConfigureRun(config SidecarAgentConfig) {
	if a == nil {
		return
	}
	if config.OnError != nil && a.Runner != nil {
		a.Runner.onError = config.OnError
	}
	if grace := strings.TrimSpace(config.GracePeriod); grace != "" {
		a.runMu.Lock()
		a.gracePeriod = grace
		a.runMu.Unlock()
	}
	if config.Serve != nil {
		a.serve = config.Serve
	}
	if config.Shutdown != nil {
		a.shutdown = config.Shutdown
	}
}

// drainGracePeriod 让管理快照和摘流命令读取同一份生效配置。
func (a *Agent) drainGracePeriod() string {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	return a.gracePeriod
}

// Start 在后台启动 watch/replay 主链，并返回异步错误通道。
func (a *Agent) Start(ctx context.Context) <-chan error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	// 如果错误通道尚未初始化，则先初始化一份带缓冲通道。
	if a.errors == nil {
		a.errors = make(chan error, 1)
	}
	if a.runDone != nil {
		return a.errors
	}
	a.runDone = make(chan struct{})
	if a.stopping {
		close(a.runDone)
		close(a.errors)
		return a.errors
	}
	runCtx, cancel := context.WithCancel(ctx)
	a.runCancel = cancel
	go func() {
		defer close(a.runDone)
		defer cancel()
		defer close(a.errors)
		if a.Runner == nil {
			a.errors <- &LifecycleRunError{Err: errors.New("runner is required")}
			return
		}
		if err := a.Runner.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			a.errors <- &LifecycleRunError{Err: err}
		}
	}()
	// 返回异步错误通道给业务侧消费。
	return a.errors
}

// Run 启动 agent 主链；如果配置了业务 serve/shutdown，也会统一托管业务服务生命周期。
func (a *Agent) Run(ctx context.Context) error {
	// 先启动 watch/replay 主链，并拿到异步错误通道。
	lifecycleErrCh := a.Start(ctx)

	// 默认没有业务 serve 时，不创建业务错误通道。
	var serveErrCh <-chan error
	// 如果业务侧提供了阻塞运行函数，则在后台启动它。
	if a.serve != nil {
		ch := make(chan error, 1)
		serveErrCh = ch
		go func() {
			// 把业务服务运行结果透传到统一主循环。
			ch <- a.serve(ctx)
		}()
	}

	// 持续等待上下文、生命周期错误或业务服务退出。
	for {
		select {
		case <-ctx.Done():
			// 外层上下文结束时，统一走收尾流程。
			return a.finishRun(nil)
		case err, ok := <-lifecycleErrCh:
			// 生命周期错误通道关闭后表示后台协程已结束。
			if !ok {
				// 如果没有业务服务要托管，则可以直接退出。
				if serveErrCh == nil {
					return a.finishRun(nil)
				}
				// 否则把生命周期通道置空，继续等待业务服务退出。
				lifecycleErrCh = nil
				continue
			}
			// 一旦收到生命周期错误，就包装成分阶段错误返回。
			if err != nil {
				return errors.Join(&AgentRunError{
					Stage: AgentRunStageLifecycle,
					Err:   err,
				}, a.finishRun(nil))
			}
		case err := <-serveErrCh:
			// 业务服务退出后，统一走摘流、注销和关闭收尾。
			return a.finishRun(err)
		}
	}
}

// Drain 使用默认宽限期对当前服务发起摘流。
func (a *Agent) Drain(ctx context.Context) error {
	// 没有控制器时无法定位当前服务，直接返回错误。
	if a == nil || a.Controller == nil {
		return errors.New("controller is required")
	}
	a.stopRunner()
	// 统一委托控制器使用固定 ServiceNode 发起摘流。
	return a.offline(ctx, wire.DrainAction)
}

// Deregister 对当前服务发起注销。
func (a *Agent) Deregister(ctx context.Context) error {
	// 没有控制器时无法定位当前服务，直接返回错误。
	if a == nil || a.Controller == nil {
		return errors.New("controller is required")
	}
	a.stopRunner()
	// 统一委托控制器使用固定 ServiceNode 发起注销。
	return a.offline(ctx, wire.DeregisterAction)
}

// Shutdown 先摘流再注销，适合业务服务优雅退出路径直接调用。
func (a *Agent) Shutdown(ctx context.Context) error {
	// 没有控制器时无法执行摘流和注销，直接返回错误。
	if a == nil || a.Controller == nil {
		return errors.New("controller is required")
	}
	a.stopRunner()
	// 即使摘流失败也要尝试注销，并保留两步的错误。
	drainErr := a.offline(ctx, wire.DrainAction)
	return errors.Join(drainErr, a.offline(ctx, wire.DeregisterAction))
}

// stopRunner 取消并等待在途注册；此后同一个 Agent 不再重新启动。
func (a *Agent) stopRunner() {
	if a.Controller != nil {
		a.Controller.stopReplay()
	}
	a.runMu.Lock()
	a.stopping = true
	if a.runCancel != nil {
		a.runCancel()
	}
	done := a.runDone
	a.runMu.Unlock()
	if done != nil {
		<-done
	}
}

// offline 停止自动重放后按已确认的归属发起下线。
func (a *Agent) offline(ctx context.Context, action wire.OfflineAction) error {
	timeout := a.requestTimeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := a.Controller.offline(opCtx, a.Source, action, a.drainGracePeriod())
	if err != nil {
		a.Controller.RecordError(err)
	}
	return err
}

// Status 返回生效配置和控制器状态的只读快照，不包含会话标识。
func (a *Agent) Status() Status {
	// 没有控制器时返回空状态，避免业务侧读取时 panic。
	if a == nil || a.Controller == nil {
		return Status{}
	}
	status := a.Controller.Status()
	status.BaseURL = a.baseURL
	status.GracePeriod = a.drainGracePeriod()
	return status
}

// finishRun 统一处理 Run 的退出收尾逻辑。
func (a *Agent) finishRun(serveErr error) error {
	a.stopRunner()
	ctx := context.Background()
	var failures []error
	// 先摘流，再关闭业务，最后注销；每一步失败都继续执行后续清理。
	if a.Controller != nil {
		if err := a.offline(ctx, wire.DrainAction); err != nil {
			failures = append(failures, &AgentRunError{
				Stage: AgentRunStageAgentShutdown,
				Err:   err,
			})
		}
	}
	if a.shutdown != nil {
		if err := a.shutdown(ctx); err != nil {
			failures = append(failures, &AgentRunError{
				Stage: AgentRunStageShutdown,
				Err:   err,
			})
		}
	}
	if a.Controller == nil {
		failures = append(failures, &AgentRunError{
			Stage: AgentRunStageAgentShutdown,
			Err:   errors.New("controller is required"),
		})
	} else if err := a.offline(ctx, wire.DeregisterAction); err != nil {
		failures = append(failures, &AgentRunError{
			Stage: AgentRunStageAgentShutdown,
			Err:   err,
		})
	}
	// 业务阶段错误与清理错误一并保留，供调用方逐分支判断。
	if serveErr != nil {
		failures = append(failures, &AgentRunError{
			Stage: AgentRunStageServe,
			Err:   serveErr,
		})
	}
	// 所有收尾流程都成功时，返回 nil。
	return errors.Join(failures...)
}

// BusinessMethods 返回本次启动时已验证的能力方法副本，供服务在启动登记前核对实际入口。
func (a *Agent) BusinessMethods() []string {
	return slices.Clone(a.businessMethods)
}
