# go-consul/agent 并发场景

在 go-consul 根目录运行[并发基准](../performance_benchmark_test.go)。

```bash
go test ./agent -run='^$' -bench='Parallel|ProcessEventBurst' -benchmem -count=3
```

`ControllerStatusParallel` 读取状态副本，`ControllerObserveEventParallel` 并发写入心跳观测。两者共享状态锁。管理请求由另一个锁串行化。

`RunnerProcessEventBurst` 用模拟客户端处理 16、128、512 个连接、心跳和断开事件，包含回执校验及测试桩记录开销。对照时保持样本和工具链一致。评估断线期间的真实恢复时延还要测量网络、登记、归属回查和代理确认。
