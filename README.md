# ProxyFlow Go 控制台

本地 Web 控制台。原有 **代理链路测试** 保持 Go 代理池、有界并发、超时、重试与结果口径不变；新增的 **设备注册 + 账号验证** 也完全由 Go 实现，不启动 Python、脚本或虚拟环境。

## 启动

```bash
./start.sh
```

打开控制台显示的本机地址。也可直接运行：

```bash
go run ./cmd/server
```

可选环境变量：

- `PROXY_API_URL`：默认代理领取接口。
- `VERIFIER_DEVICE_ROOT`：持久化设备状态目录，默认 `data/verification-devices`。
- `ADDR`：监听地址。

## 账号验证

页面选择“设备注册 + 账号验证”，每行输入 `账号----密码`。验证模式要求代理来源为 HTTP(S) 领取接口。账号文件会流式写入本机 SQLite WAL 任务队列，不整份载入浏览器或 Go 内存。未完成任务的密码以明文保存在权限 `0600` 的本机数据库中，便于进程重启后续跑；每条任务进入终态时立即清空密码字段，不写入设备状态、结果或日志。

并发数是上限：当设置值大于本轮账号数时，浏览器和 Go API 都会自动使用两者中的较小值。例如 555 条账号、并发设置 1000，实际并发为 555；请求值超过系统上限 4000 时仍会拒绝。

单机版不需要 Redis：SQLite 是唯一持久化真源，负责流式导入、批量领取、结果回写、重启恢复、聚合计数和服务端分页；Go 内存只保留有界 worker 和当前批次。数据可做到千万或亿级，但实际上限由磁盘容量、IOPS、代理供应和保留周期决定。只有将 worker 水平扩展到多台主机时，才建议改为 PostgreSQL 真源并增加 Redis Streams 做节点协调。

Go 服务会持久化 Anisette v3 设备身份、获取 Apple 公共头，并通过 SOCKS5 代理执行 GSA SRP `init/complete`。完成响应的 `M2` 必须通过本地校验后才会给出密码正确或双重验证结论。

### 设备身份与注册顺序

- 每台新设备先在本地生成随机 16 字节 `identifier`，再随机选择一款支持 High Sierra 的 2013–2016 Mac；固定使用 `Mac OS X 10.13.6`、Build `17G65` 和 `akd/1.0 CFNetwork/902.2 Darwin/17.7.0`。
- 型号、Client-Info 和 UA 与 `identifier`、`adi_pb` 一起写入 SQLite 设备行，后续注册、公共头和账号验证始终读取同一档案。它等价于逐槽位 `device-profile.json`，但不会为千万级设备创建千万个小文件。
- 注册按 `GsService2/lookup`、provisioning WebSocket、`midStartProvisioning`、`midFinishProvisioning` 执行；拿到 `adi_pb` 后仍保持 `registering`，只有 `/v3/get_headers` 返回的三个公共头完整时才转为可用。
- 默认公共头复用 15 次，注册、公共头和账号验证统一使用 20 秒超时；设备默认使用上限为页面中的 100 次，达到上限后删除并重新注册，未达到上限则释放回本进程的设备池。
- 老数据库中没有本地档案的设备无法证明注册时使用了同一型号，升级时会被清退并重新注册，不会伪造档案继续使用。

## 验证

```bash
go test ./...
go vet ./...
```


## 本地界面与代理配置

- “其他”是未单列卡片的结果合集，并非全是错误。点击卡片查看原始状态及数量，再按细分类别筛选；每条记录可展开完整说明。未知状态不自动判错。
- 代理来源需显式点击“保存到本机”；保存成功后输入框清空，刷新页面或重启服务后留空即可使用。账号与密码不会因此保存。
- 配置默认保存在系统用户配置目录的 `proxyflow/proxy-source.json`（macOS 为 `~/Library/Application Support/proxyflow/proxy-source.json`）。可用 `PROXYFLOW_SETTINGS_PATH` 指定绝对文件路径。父目录须为0700，文件为0600；这是文件权限保护，不是加密保险箱。
- 保存项覆盖启动时的 `PROXY_API_URL`；删除保存项后恢复启动时配置。接口只返回配置是否存在，不把已保存明文发回浏览器，不使用 localStorage 存密钥。
- 保存/删除仅允许从本机地址同源操作；不增加取代理次数、不更改验证并发，也不启动任何任务。
