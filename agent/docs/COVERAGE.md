# go-consul/agent 测试覆盖

在 go-consul 根目录执行以下命令。

```bash
go test -race -count=1 ./...
go test -count=1 ./agent -cover
```

| 用例 | 核对内容 |
| --- | --- |
| [构造](../manifest_test.go) | 外置摘要、原始字节、完整绑定、纯端点、敏感字段和配置副本 |
| [HTTP](../http_client_test.go) | 四个管理命令、拒绝重定向、响应上限、无效回执、202 和主上下文取消 |
| [SSE](../watch_source_test.go) | 握手、心跳、旧格式、分帧、大小和断线重连 |
| [重连](../runtime_test.go) | 同一代理重启时重新登记，代理身份改变时停止重放 |
| [控制器](../controller_test.go)与[恢复](../recovery_test.go) | 部分成功、同 ID 不同归属、回执丢失、过期会话、在途取消、下线超时和多阶段失败 |

这些单测使用进程内桩或回环 HTTP。真实 Consul、Envoy 和部署环境应分开验收。
