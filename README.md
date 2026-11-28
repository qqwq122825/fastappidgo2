# ProxyFlow：Go SOCKS5 有界并发测试模型

本地 Web 控制台。点击测试，批量领取代理，用 SOCKS5 请求 Google，逐条展示状态、HTTP 状态码、耗时、尝试历史与进程资源实测。

## 启动

需要 Go 1.26+（当前环境 Go 1.27.4），无 Node/npm 构建依赖。

```sh
cd '/Users/xxx/Documents/并发go2'
./start.sh
```

浏览器打开 http://127.0.0.1:8080 。已将提供的代理接口保存在权限为 600 的 `.env.local`；不进版本库、不嵌入前端、不写入报告。分享源码包不含该文件，需自行配置 `PROXY_API_URL`。

默认完成条件为 **status_only**：GET 请求收到完整的最终响应头后记录 HTTP 状态，不继续读取最终正文；页面不会把它说成整页下载成功。也可选择 **sample_body** 保留最多64KiB正文读取诊断。

默认总任务 **1000**、并发 **1000**、代理池 **1000**、目标 `https://www.google.com/`、单次超时 20 秒、最多尝试 3 次。后续把总任务/并发改成 **2000** 即可，代理池仍可保持 1000（只取一批），也可设成 2000（最多两批）。代理可复用，**不会每个任务都调用取代理接口**。

## 架构

```text
浏览器：提交/取消任务 + 每秒获取一次状态 + 每页渲染50条
                         │
                Go HTTP API（单活动测试）
                         │
       代理预取 1～2 批，每批≤1000，失败不偷偷追加付费领取
                         │
             不可变代理池 + 原子轮询复用
                         │
        有界 worker pool（1～2000），无忙等/无无限队列
                         │
 每次尝试独立 Transport → SOCKS5 CONNECT（远端DNS）→ TLS → Google
                         │
 真实结果/有限退避重试/取消/CPU每秒采样 → 任务快照 → Web
```

### 为什么不会因实现方式混用连接

- 代理是复用的**配置**，不是共享同一个 `net.Conn`。每次尝试独占 Transport/连接；不同 goroutine 不会同时写同一个 SOCKS5 连接，也不会把 A 代理的连接复用给 B 代理。
- Go 网络等待由运行时处理；worker 上限固定，无忙轮询。状态使用互斥锁，代理选择使用原子计数；不会为每个状态变化生成新 goroutine。
- 每次尝试带独立 context 超时；单个代理超时不取消其他任务。全局取消会中断领取、拨号、TLS 和响应等待。
- 关闭响应体和闲置连接；不用环境 HTTP_PROXY，不直连兜底，不关闭 TLS 证书验证。
- 网络重置/提前断开/超时可按上限重试，使用池中下一条代理；代理认证或 TLS 验证错误直接终止。全部尝试历史由 API `tasks[].attempts` 保留。
- `status_only` 不显式读取最终响应体；`sample_body` 才最多读取64KiB并保留读取错误。两种均不宣称下载完整页面；自动重定向过程中Go可能读取少量中间响应体。

**不能承诺远端永不 reset。** 代理“无限并发”不等于本机 FD、端口、带宽、代理链路、Google 都无限。多个代理端点也不等于多个不同出口 IP；Google 仍可返回 403/429/CAPTCHA。程序显示真实 HTTP/错误，不伪造成功。不得用来绕过访问限制。

## CPU 与内存统计

每秒一次 `getrusage(RUSAGE_SELF)`（瞬时/峰值最小有效窗口250ms；结束时极短尾窗不重置瞬时/峰值，累计平均仍更新） 用户态+内核态 CPU 时间差 / 墙钟时间；包括服务端调度、网络、TLS、状态 API 和采样本身，不包含浏览器/本地压测fixture/远端代理。CPU **单逻辑核满载=100%**，多核可超过 100%。

- `cpu_percent`：最近采样区间；`cpu_average_percent`：从本次测试开始的平均；`cpu_peak_percent`：采样区间峰值，不是微秒级绝对峰值。
- `cpu_machine_percent`：最近区间 CPU / 逻辑核数；不能拿它冒充单核占用。
- 网络等待通常低 CPU，但 1000/2000 次建连、TLS 握手和集中完成会有 CPU 峰值，不保证始终低于某个百分比。
- RSS 峰值是**进程生命周期**峰值；Go 堆是当前采样值。Linux 支持当前 RSS；macOS 当前 RSS 不支持时显示“不可用”，不会伪装 0 MB。FD 是采样值，不是全程精确峰值。
- 同时只允许运行一个测试，避免多次点击叠加并发；进程只保留最近三次任务，重启不保留记录。采样进程内其他 HTTP 工作也计入 CPU。

## 验证与压测

```sh
go test -race ./...
go vet ./...
# 本地 fixture 提供真正的 SOCKS5 隧道，不访问 Google、不消耗付费代理。
go run ./cmd/mockproxy -http 127.0.0.1:19090 -socks 127.0.0.1:19091 -delay 10s
# 另开终端（需已启动 Web 服务）：
go run ./cmd/loadtest -proxy-api 'http://127.0.0.1:19090/proxies?num=1000' \
  -target http://127.0.0.1:19090/target -total 2000 -concurrency 2000 \
  -proxy-count 1000 -task-timeout 30 -require-peak 2000 -require-requesting 2000 \
  -json artifacts/local-report.json
```

`peak_active` 是同时处理中的任务数；`peak_requesting` 是取得 HTTP 连接后尚未结束的任务数（重定向期间不能严格等同已连接 socket 数）。本地无重定向压测还从 fixture 的 `peak_targets`/`peak_socks` 独立核实真实同时连接。总共完成 2000 条不等于同时在线 2000 条。

本地 fixture 的等待时间/明文 HTTP 与公网代理+Google TLS 条件不同；不能拿本地 CPU 当作真实 Google CPU。实测报告在 `artifacts/`，真实 Google 测试和本地模型测试分别标记。

## HTTP API

- `GET /api/config`：无密钥的界限/默认值。
- `POST /api/runs`：JSON `{ "total":1000, "concurrency":1000, "proxy_count":1000, "target_url":"https://www.google.com/", "timeout_seconds":20, "max_attempts":3, "proxy_ttl_seconds":60, "response_mode":"status_only" }`。省略 `proxy_api_url` 使用服务端配置。
- `GET /api/runs/{id}`：含 `tasks`、`resources`、`proxy_fetches`、峰值等。
- `POST /api/runs/{id}/cancel`：取消运行。

状态：`queued → fetching_proxy（从已取池中取用） → connecting → requesting → succeeded`；可进入 `retrying / failed / canceled`。2xx 为成功；Google 非2xx保留状态码。初始代理接口失败时，所有未启动任务都会明确失败，不会默默直连。

## 安全与部署边界

只监听 `127.0.0.1:8080`。这是本机操作工具，含可配置出站目标，**不要直接公网暴露**；远程部署必须先加鉴权、目标/代理供应商白名单、配额与 HTTPS。当前接口 URL 自带认证参数且供应方使用 HTTP，会在传输途中明文暴露，建议供应商支持时改用 HTTPS，并妥善管理/轮换凭据。

先看 `ulimit -n`；2000 路测试的客户端和 SOCKS 服务各需充足 FD，本地同机fixture会额外占用 FD/端口。代码不擅自修改系统限制或内核参数。代理有效期应覆盖整轮测试；大总量/小并发时预取代理可能过期，应减小单批任务或更换长效代理。

实现依据：[Go Transport 官方文档](https://pkg.go.dev/net/http#Transport)、[官方 SOCKS5 ContextDialer](https://pkg.go.dev/golang.org/x/net/proxy#ContextDialer)。

## 历史模型压测（2026-11-27，分阶段诊断之前的实现）

| 场景 | 最终结果 | 并发证据 | 进程平均 CPU | 采样峰值 CPU |
|---|---|---|---|---|
| 本地真实 SOCKS5，目标延迟10秒 | 1000/1000 HTTP200 | fixture同时目标连接峰值1000 | 3.56% | 旧短尾采样，不作结论 |
| 本地真实 SOCKS5，目标延迟10秒 | 2000/2000 HTTP200 | fixture同时目标连接峰值2000 | 6.62% | 旧短尾采样，不作结论 |
| 真实提供商 SOCKS5 → Google HTTPS | 1000/1000 HTTP200（105条需重试） | 活动任务1000，HTTP请求中峰值471 | 7.91% | 23.99% |

CPU均为单核100%口径，本机10逻辑核；这是一次环境实测，不是其他机器/链路的保证。真实Google整轮约32.32秒，代理API调用1次，领取1000个端点。895条首试成功、102条第2试成功、3条第3试成功。失败尝试中有42次超时、65次远端提前关闭、1次非2xx；这些均保留在报告，不把最终成功冒充全程零错误。

另已注入3次真实TCP RST：10条任务通过有限重试全部HTTP200，报告保留3条 `connection_reset` 历史。`go test -race ./...`、`go vet ./...`、前端语法检查通过。详见 `artifacts/VERIFICATION.txt` 和 `artifacts/google-1000.json`。

## 阶梯诊断：1 → 10 → 100（无重试）

先取100个代理端点一次，在60秒内依次使用同一列表的前1/10/100条（任务与端点分配为并发轮询，不以任务ID假设端点顺序）。公网目标均为Google HTTPS，单次上限20秒，无自动重试。

| 并发 | 首试HTTP200 | 执行整批耗时 | CPU平均（单核100%） | 首波启动跨度 |
|---|---|---|---|---|
| 1 | 1/1 | 2.758s | 0.97% | 0ms |
| 10 | 10/10 | 4.643s | 1.71% | 0.478ms |
| 100 | 96/100 | 14.360s | 3.30% | 0.638ms |

100条并非每条耗时14.36秒：3秒内45条成功，4秒内78条，5秒内87条，最后一条成功在8.387秒。4条失败中最后一条TLS超时在14.36秒结束。成功请求中位数3.024秒。同一端点在三轮耗时2.758/2.729/2.722秒，未见随并发数成比例增加。

失败细分：2条SOCKS5握手阶段远端关闭，1条TLS阶段关闭，1条TLS等待约10秒超时（之前SOCKS5建连约4.36秒）。这更支持代理/网络长尾，不足以证明Go运行时有bug或保证它绝不可能有bug。

另外首个独立领取的单代理试验曾在11.508秒提前关闭；同一端点随后curl可以200。不能拿一次成功/失败断言客户端因果。稍后复查既有失败端点及两个此前成功端点，curl与Go都无法握手；原始SOCKS5问候收到HTTP611 Authentication Required，而非SOCKS5响应。用户随后给出约60秒TTL，该现象与过期/鉴权失效相符；不能把最初60秒内的4条失败一概归为过期。

本地固定3秒目标对照（已修正CPU短尾采样）：1/10/100路全部成功，执行时间3.001/3.002/3.011秒；平均CPU0.49/0.70/1.90%，采样峰值0.52/0.85/3.10%。本地不含公网TLS成本，不能替代公网性能承诺。

详见 `artifacts/staged-google/summary.json`、`artifacts/staged-google/completion-curve.json` 和 `artifacts/staged-local-cpu-fixed/summary.json`。阶梯脚本退出0代表诊断执行完成，不代表全部目标成功；请读取succeeded/failed。

## 模块边界、统一起跑与本机资源预检

- `internal/server/http.go`：参数校验、API、禁止重叠测试。
- `internal/server/runner.go`：所有首批worker先就绪，再通过同一个startGate释放；预取和执行分别计时。
- `internal/server/pool.go`：不可变端点和租约列表、原子轮询，跳过已过期代理。
- `internal/server/types.go`：请求、快照、每次尝试及阶段耗时。
- `internal/proxyfetch`：领取格式、SOCKS5、TLS、TTFB与安全错误。
- `internal/resources`：CPU/内存/FD采样，不改变调度和系统配置。
- `internal/hostlimits`：读取实际进程RLIMIT_NOFILE及OS上限，不拿shell的ulimit替代。

真实Go进程FD软限制61440、macOS内核单进程61440，预留256后FD理论预算61184（不是性能承诺）。1000/2000连接无需再提高本机限制；系统总FD122880还由其他进程共享。启动日志和API配置会显示当前值，并在本机预算不足时拒绝启动过大的测试。`GOMAXPROCS=10`与本机10逻辑核一致，不应为了1000并发盲目设成1000。

在Unix上Go运行时可能自动把自己的软限制提高到允许值，详见[Go官方说明](https://go.dev/doc/go1.19#runtime)。因此shell打印1048575不代表服务能打开那么多FD。FD耗尽通常表现为`too many open files`，远端reset不是同一种错误。代理比直连多了一段SOCKS5/远端DNS链路，不会免除CPU、FD、端口及网络限制。

## 代理60秒租约（可配置）

`proxy_ttl_seconds`默认60，按取代理请求前的时间保守计时；安全余量为`min(5秒, TTL/10)`，默认可用窗口约55秒。到安全截止前不再分配该端点；单次访问也受租约截止约束。所有池条目过期时明确报`proxy_expired`，不把它伪装成Go连接错误，也不暗中追加付费领取。下一轮测试重新取1～2批。实际供应商TTL需核实，此处60秒来自用户提供的近似值。

租约测试用阻塞的SOCKS5握手验证：TTL1秒、任务2条、并发1，约0.9秒到安全截止，2条均明确proxy_expired，仅领取1次，SOCKS socket关闭，无无限重试。`go test -race ./...`包括这一用例。

## 最新诊断修正：状态码与正文完成分开

确认的实现问题：旧默认在收到HTTP200后继续读取最多64KiB，可能因慢/截断正文把已返回的状态码变成失败。默认Web/API现在使用`response_mode=status_only`；`sample_body`保留旧检查语义，历史报告不重新计数。429等非2xx仍明确失败，不关闭TLS校验、不直连回退，不忽略响应头之前的网络错误。

本地真实SOCKS5可控回归：目标立即发200头、正文等3秒，旧代码约3002.24ms返回，新状态模式约1.02ms返回，正文模式仍约3002.55ms；截断正文/正文超时在状态模式不再改变已收到的码，但正文模式保留错误。无正文却延迟完整headers400ms仍要等完整头，不能把TTFB等同完整响应头。

时序字段新增`headers_ms`（从调用入口到最终完整响应头）、`body_read_ms`和`body_bytes`。原`connect_ms`还进一步拆为`proxy_dial_ms`（连代理入口，可包含其DNS）与`socks_handshake_ms`（SOCKS协商、代理远端DNS和目标建连的合计），不能把后者单独称为协议CPU耗时。

1000样本离线分析：55条提前关闭中约48条发生在TLS之前，读正文只解释其中1条；27个超时中10个在已收到200之后。两次100/1000测试的代理入口不同、端点无交集，不能把全部延迟差异都归因于并发数。见`artifacts/diagnostic-analysis-1000-vs-100.txt`。

小规模真实代理正反顺序对照：
```sh
# 在本地通过.env.local导出PROXY_API_URL，勿把凭据放命令行或日志
set -a; . ./.env.local; set +a
go run ./cmd/diagnose -connections 20 -timeout 20s -proxy-ttl 60s \
  -target https://www.google.com/ -json /Users/xxx/Documents/并发go2/artifacts/diagnostic-ab.json
```
每批20端点领取一次，总共两批；同批先状态/后正文，另一批反序，80次请求，无自动重试。两轮共享原租约，不因重测重置有效期。资源字段明确属于诊断工具进程，不冒充Web服务CPU。较小样本只能检验此完成条件的影响，不能外推1000并发成功率。

[Go官方文档](https://pkg.go.dev/net/http#Response)说明响应头与按需流式读取的Body分离；本修正不等同绕过网络错误，只明确用户选择的完成条件。

### 最新修正后的真实小规模验证（2026-11-27）

两批各20个代理，只领取两次，AB/BA反序，共80个无重试请求；未过期、未触发429停止条件。结果：状态模式38/40，正文模式37/40；成功样本中位总耗时2.524/2.851秒。37对两种模式都成功的端点，正文模式减状态模式的总耗时差中位0.350秒。样本小且仍有网络波动，不证明成功率显著提升，更不代表1000公网任务已全好。

状态模式本机代理拨号中位1.90ms，后续SOCKS段中位1120.64ms（含代理远端DNS和Google建连），TLS中位592.94ms；这些是各阶段独立分布的中位数，不能直接相加。它支持后续重点查SOCKS/远端链路，不足以单独断定网关CPU或某方限流。正文模式真实读取正文中位336.68ms。

工具进程CPU平均0.87%、采样峰值3.69%（单核100%，不是8080服务CPU）。

修正后的Web服务本地1000真实SOCKS连接回归：目标统一延迟3秒，1000/1000成功、0失败，执行3.087秒；fixture独立记录目标同时连接峰值1000，代理接口调用1次。服务CPU平均8.87%、采样峰值18.94%，单核100%。这是本地受控目标，不是Google性能保证；本轮未重复1000公网压力。

报告：`artifacts/diagnostic-ab-status-vs-body.json`、`artifacts/diagnostic-local-1000-status.json`、`artifacts/body-diagnostic/BASELINE.stdout`、`MODIFIED.stdout`、`SAMPLE_BODY.stdout`。`ROLLBACK.sh --previous COPY` 可还原本次排查前的源码；无该参数维持原始空目录基线回滚，均拒绝操作当前工作区。
