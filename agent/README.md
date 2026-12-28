# go-consul/agent 裸机接入

`go-consul v0.5.1` 使用管理协议 v2，依赖 `go-control-contract v0.0.1` 和 `go-micro v1.8.0`。升级时须同时使用支持协议 v2 的 Sidecar 和构建能力文件。使用 sidecar-agent `v0.1.0` 的服务请保持原 SDK。

## 启动

先准备与可执行文件同批构建的 [v2 构建能力文件](https://github.com/fireflycore/go-control-contract/blob/v0.0.1/routing/testdata/orders.build.json)。发布方将其与目标服务身份绑定，在目标范围预置[发布对象](https://github.com/fireflycore/go-control-contract/blob/v0.0.1/routing/testdata/orders.json)，由部署单独下发该对象的 SHA-256。SDK 根据节点配置重新绑定并核对发布摘要，不读取构建文件旁的 `capability.sha256`。文件默认路径为 `dep/protobuf/gen/capability.json`，上限 1 MiB。旧 `gateway.manifest.json` 无法直接使用。无业务方法的授权服务也要提供[显式端点声明](https://github.com/fireflycore/go-control-contract/blob/v0.0.1/routing/testdata/authz.build.json)。

`opts` 由业务完成初始化。固定本进程的实例 ID，配置服务逻辑端口、实际监听端口、权重、协议和可选探测参数。示例中的 `expectedDigest` 来自受控发布配置。

```go
package example

import (
    "context"
    "github.com/fireflycore/go-consul/agent"
)

func Run(ctx context.Context, opts *agent.ServiceOptions, expectedDigest string,
    serve agent.ServeFunc, shutdown agent.ShutdownFunc) error {
    a, err := agent.New(opts, agent.SidecarAgentConfig{CapabilityDigest: expectedDigest})
    if err != nil {
        return err
    }
    a.ConfigureRun(agent.SidecarAgentConfig{Serve: serve, Shutdown: shutdown})
    return a.Run(ctx)
}
```

- `New` 验证原始文件字节、应用、服务、协议、DNS 和逻辑端口。缺文件、摘要不符、未知字段、非规范字节和无声明的空能力都阻断启动。只发送允许登记的字段和摘要，不传应用密钥、方法、HTTP 映射或 descriptor。
- `New` 在配置副本上补齐默认值。管理地址默认是 `http://127.0.0.1:18600`，可通过 `BaseURL` 覆盖。留空的 `WatchURL` 由生效的管理地址追加 `/watch` 得到。管理口和 watch 必须同源，禁止 URL 凭证、查询参数和片段，两类请求均禁用重定向。
- 在启动前调用 `ConfigureRun` 配置回调，传入非空的 `GracePeriod` 可覆盖摘流宽限期。同步 `OnError` 应及时返回，需要停机时通知外层取消上下文。单独调用 `Start` 时由调用方消费错误通道并负责下线。一个 Agent 只用于一个进程生命周期。

启动登记前，用 `a.BusinessMethods()` 取本次核验过的能力方法副本，与业务服务实际注册的方法双向比对。它不重读文件，方法也不会进入登记请求。纯端点声明返回空集合。发布方可以只批准其中一部分方法。

`a.Status()` 从装配完成起就提供生效的管理地址、摘流宽限期和已核验的能力摘要。管理端口每次请求读取一次 `status := a.Status()`，用 `status.ManagementView()` 输出 `/ready` 和 `/info` 的 `sidecar` 字段。该视图保留零值和字段顺序，不包含 `AgentId`。

用同一份快照的 `status.RegistrationReady()` 判断本地登记是否就绪，再结合服务自身依赖决定 `/ready` 响应。登记就绪同时要求连接、登记、有效代次、最近一次 Serving 回执和已确认租约，开始停止后立即为假。该值不代表最新目录健康、发布代次或代理确认。

## 登记和恢复

`GET /watch` 的首个事件须为 v2 `connected`，包含 agent 身份、运行轮次和会话。每 5 秒一次的心跳只说明连接存活。SDK 在 15 秒未收到有效事件时断开重连，默认重连间隔 1 秒，单帧上限 128 KiB。旧 `data: ok`、缺失身份、重复握手和未知字段都无法触发登记。

[四个管理命令](https://github.com/fireflycore/go-control-contract/blob/v0.0.1/agent/protocol.go)均带顶层 `version: 2`、`agent_run_id` 和 `session_id`。请求上限 64 KiB，响应上限 256 KiB。SDK 同时核对 HTTP 状态、版本、成功标志、业务码、时间、实例和状态。空 200、坏 JSON 或不一致回执均无法确认成功。会话只用于淘汰旧请求，本机通道和调用者认证仍需部署保障。避免记录原始事件或命令。

| 观察 | 处理 |
| --- | --- |
| 首次连接或正常重连 | 用固定节点登记。相同运行轮次内核对已知代次。代理身份不变且运行轮次改变后重新登记，不能沿用旧代次 |
| 超时、响应丢失或临时依赖故障 | 在当前会话按 1、2、4 秒递增退避，最高 30 秒。先按固定 ID 查询归属。202 待确认时继续查询。仅在本轮还没有已确认代次且明确缺失时重新登记 |
| Registering、Registered 或 Serving 的租约未知 | 沿用原节点完成登记或续租。已确认的 Serving 和 Isolated 可以直接恢复观察结果 |
| 409 stale_session | 丢弃过期连接，重新握手 |
| 代理身份改变、登记身份冲突、代次过期、已下线或输入拒绝 | 停止自动登记。明确拒绝不能赋予 SDK 后续清理权限 |

`Status()` 不暴露会话标识。查看 `Connected`、`Registered`、`AgentRunId`、`SlotGeneration`、`State`、`LeaseStatus`、`IsolationReason` 和最近错误。状态是最近收到的回执，心跳不会刷新实例健康。隔离仍保留归属。要查询当前状态，可通过独立有效会话调用 `ApiClient.Ownership`。流量是否可达还要核对发布代次、健康目录、Envoy 确认和真实请求。

## 摘流和退出

`Drain`、`Deregister`、`Shutdown` 和 `Run` 收尾都永久停止该 Agent 的自动登记，取消并等待在途登记结束。每个清理动作单独建立一次短连接，不启动重连循环。先核对原 agent 和运行轮次，再查询固定实例。若先前回执丢失，须核对完整登记内容才能采用查询所得代次。已知代次变化、跨轮次或身份不符时禁止写入。

`Run` 退出时依次尝试摘流、调用业务关闭回调和注销，各阶段错误会合并返回。直接调用 `Shutdown` 时只执行摘流和注销。两种路径在 `grace_period` 留空时都使用协议默认值 `20s`。此前依赖空值跳过摘流的接入方，升级后也会发起摘流。尚未尝试登记的实例不会发送下线命令。

每个下线动作默认预算 3 秒，最多核对 4 轮，间隔 50、100、200 毫秒。202 `offline_pending` 表示本机已受理，可通过同一 Agent 再确认原动作。超时后核对 `OfflineAction` 和 `RemoteConfirmed`，不得恢复登记。

**业务排空由调用方负责。** 宽限期不会让 SDK 自动等待代理收敛。需要独立控制排空时，用 `Start` 启动，先 `Drain`，确认所有代理已撤销端点、业务在途请求结束后再 `Deregister`。Consul 确认本身无法隔离断开 ADS 的旧代理。

[测试覆盖](docs/COVERAGE.md) · [基准测试](docs/BENCHMARK.md) · [并发场景](docs/PERFORMANCE.md)
