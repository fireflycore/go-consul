# go-consul/agent 基准测试

在 go-consul 根目录执行以下命令。

```bash
go test ./agent -run='^$' -bench='ParseCapability|NewServiceNode|ControllerOnConnected|EmitWatchEvent' -benchmem
```

[基准代码](../benchmark_test.go)分别测试原始能力字节验证、读取本地文件构造节点、使用模拟客户端处理连接和解析结构化握手。节点构造包含文件读取，连接测试不含网络及 Consul 延迟。记录 Go 版本、CPU 和样本规模后再比较结果。旧版 manifest 方法提取数据不适用于 v2。
