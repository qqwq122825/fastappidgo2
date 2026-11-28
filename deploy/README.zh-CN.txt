ProxyFlow Linux 部署说明
=======================

一、这个 ZIP 是什么

这是已经编译好的 Go 服务，网页已嵌入程序，不需要在 Linux 主机上安装 Go、Node.js 或 npm。
包内同时提供 Linux amd64 和 arm64 静态程序，安装/启动脚本按主机架构选择。
发行包默认固定监听 127.0.0.1:18080；它没有公网登录鉴权，不应直接暴露给互联网。
需要 Linux 基本命令和 curl；校验清单需要 sha256sum，命令行解压另需 unzip。
systemd 安装还需要 systemctl、getent、groupadd、useradd（Ubuntu/Debian 常见环境可提供），不需要 Go/Node 运行时。

解压后顶层目录 proxyflow/ 包含：
  install.sh                 systemd 安装脚本（root 执行）
  run.sh / stop.sh            不使用 systemd 的后台启动/停止脚本
  rollback.sh                systemd 已有 previous 版本时的版本回退脚本，不是卸载脚本
  proxyflow.env.example      无秘密配置模板
  proxyflow.service          systemd 服务模板
  MANIFEST.sha256 / VERSION   包内校验清单与版本
  bin/linux-amd64/proxyflow   x86_64 Linux 程序
  bin/linux-arm64/proxyflow   aarch64/arm64 Linux 程序
  README.zh-CN.txt            本说明

当前地址 http://104.153.101.12:39210/home 是服务器管理面板，不是本程序地址。
标准 TLS 连接探测成功，但 /home 在未登录状态下返回 HTTP 404；尚未登录面板或部署本应用。
这不表示服务器不可达，也不表示 ProxyFlow 已经装好。
39210 只是已知面板端口，不是已确认的 SSH 端口。本文不会猜测 SSH 端口、用户或密码。
只有面板地址仍不足以代替上传权限、终端或 SSH 凭据；安装命令必须在目标 Linux 主机执行。

二、通过面板上传并准备配置

1. 用面板文件管理器上传 ZIP 到非公开 Web 目录，再解压。
   不要把真实代理配置放进站点公开目录；不要上传包含原开发机 .env 的目录。
   若面板不能执行终端命令，需要取得该主机的终端/SSH 权限后再安装。

2. 在目标主机终端进入解压后的 proxyflow/，检查架构和清单：

     cd /PATH/TO/proxyflow
     uname -m
     sha256sum -c MANIFEST.sha256

   /PATH/TO/proxyflow 需要替换为实际解压目录。
   x86_64 对应 amd64，aarch64/arm64 对应 arm64；其他架构不要强行执行。
   必须在修改模板或其他包内文件之前核对清单；校验失败先检查上传是否完整。

3. 创建本机专用配置并编辑。可以使用面板的可信编辑器，或主机上的 nano/vi：

     cp proxyflow.env.example proxyflow.env
     chmod 600 proxyflow.env
     nano proxyflow.env

   把 PROXY_API_URL 的整个占位 URL 换成真实代理接口地址，保留所需参数和外层引号。
   proxy-provider.invalid / REPLACE_ME 都是占位，不能用于测试。
   不要把令牌直接写进启动命令、聊天记录、截图或版本库。
   同一配置也可填写直接的 SOCKS5 地址；不要把密码放进本文或 ZIP。
   PROXY_API_URL 必填；缺少有效配置时不要开始真实测试。

4. 面板解压若未保留脚本执行位，执行：

     chmod 750 install.sh run.sh stop.sh rollback.sh

三、推荐：使用 systemd 安装

前提：主机使用 systemd，操作者有 sudo/root 安装权限。没有 systemd 时使用下一节。
首次安装会读取解压目录的 proxyflow.env，并安装到受限配置位置。

     sudo ./install.sh
     sudo systemctl status proxyflow --no-pager
     sudo systemctl show proxyflow --property=LimitNOFILE --value
     curl --fail --silent --show-error --connect-timeout 3 --max-time 5 http://127.0.0.1:18080/healthz

/healthz 正常返回包含 "ok":true 的 JSON。它只检查本机服务，不调用取代理 API，也不测试 Google。
上面的 LimitNOFILE 应返回 65535；这是 3000 验证并发的最低建议基线，为 socket、SQLite WAL、日志和运行时文件留出余量。若仍显示 4095/4096，不要直接跑 3000 并发；先检查实际运行单元和进程限制：

     sudo systemctl cat proxyflow
     pid=$(systemctl show proxyflow --property=MainPID --value)
     grep 'Max open files' "/proc/$pid/limits"

如果是早期手工安装或自定义服务名（例如 fastgo2.service），不要只修改当前 shell 的 ulimit；应为实际 systemd 单元添加持久化 drop-in：

     sudo systemctl edit fastgo2

写入并保存：

     [Service]
     LimitNOFILE=65535

然后执行并复核实际进程：

     sudo systemctl daemon-reload
     sudo systemctl restart fastgo2
     sudo systemctl show fastgo2 --property=LimitNOFILE --value
     pid=$(systemctl show fastgo2 --property=MainPID --value)
     grep 'Max open files' "/proc/$pid/limits"

安装和启动脚本不自动领取付费代理、不自动测试 Google；需要你在网页明确点击执行。
健康检查通过也不代表代理质量、Google 连通性或 1000 并发测试已经通过。

安装布局：
  专用系统用户 proxyflow           服务以此用户运行，不以 root 运行
  systemd 服务名 proxyflow
  /opt/proxyflow/releases/VERSION   按版本保存的只读程序文件
  /opt/proxyflow/current            当前版本符号链接
  /opt/proxyflow/previous           上一版本链接（首次安装可能不存在）
  /etc/proxyflow/proxyflow.env      运行配置，root:proxyflow，权限 640

可核对权限：

     sudo ls -l /etc/proxyflow/proxyflow.env

修改已安装配置并重启：

     sudoedit /etc/proxyflow/proxyflow.env
     sudo chown root:proxyflow /etc/proxyflow/proxyflow.env
     sudo chmod 640 /etc/proxyflow/proxyflow.env
     sudo systemctl restart proxyflow

查看日志、停止和再次启动：

     sudo journalctl -u proxyflow -n 80 --no-pager
     sudo systemctl stop proxyflow
     sudo systemctl start proxyflow

只有已有有效 previous 版本时，才可在解压包目录使用：

     sudo ./rollback.sh

这只是 systemd 程序版本切换，不是卸载、不是配置恢复，也不重新执行代理测试。
首次安装无 previous 时不能回退；不要把它当作删除服务/删除数据的工具。

四、不使用 systemd：run.sh / stop.sh

不要与上面的 systemd 实例同时启动，否则都会争用 127.0.0.1:18080。
run.sh 明确拒绝 root：它会 source 普通用户自行管理的 env 文件，只允许普通用户使用。
非 systemd 模式会尝试把当前 shell 的软限制提到 65535；如果当前用户的硬限制不允许，脚本会显示警告，高并发前需由管理员调整 limits.conf/PAM 或改用 systemd。
若面板终端当前是 root，推荐 sudo ./install.sh 的 systemd 方案；服务的 EnvironmentFile 只解析环境配置，不执行 shell。
解压目录内必须已创建并正确填写 proxyflow.env，权限建议 600。

     cd /PATH/TO/proxyflow
     ./run.sh
     curl --fail --silent --show-error --connect-timeout 3 --max-time 5 http://127.0.0.1:18080/healthz

run.sh 后台启动，默认读取 ./proxyflow.env。
日志：./runtime/proxyflow.log
PID： ./runtime/proxyflow.pid

查看日志与停止：

     tail -n 80 runtime/proxyflow.log
     ./stop.sh

这不是 systemd 服务：主机重启后不会因为执行过 run.sh 就自动启动。
更新配置后先 stop.sh，再 run.sh。不要手工删除 PID 文件来启动第二个重复进程。

五、安全打开网页：从你自己的电脑建立 SSH 隧道

先向主机提供方确认 SSH_PORT 和 USER，不要把 39210 当成已知 SSH 端口。
下面命令在你的电脑执行，不是在服务器管理面板的远程终端执行：

     ssh -N -p SSH_PORT -L 18080:127.0.0.1:18080 USER@104.153.101.12

保持 SSH 会话打开，然后在你自己电脑的浏览器访问：

     http://127.0.0.1:18080/

若本机 18080 已被占用，可只改隧道左侧本机端口，例如：

     ssh -N -p SSH_PORT -L 18081:127.0.0.1:18080 USER@104.153.101.12

此时浏览器使用 http://127.0.0.1:18081/，服务器程序仍监听 127.0.0.1:18080。
不要把自己的 SSH 密码或密钥发给其他人来代操作。

如必须通过管理面板反向代理访问，应先建立 HTTPS 和访问鉴权，再单独配置反代。
本部署包不自动添加公网反代、修改防火墙或取消 TLS 验证；不要直接发布未鉴权的控制台。

六、真实测试与本机/国外主机 A/B 对比

页面点击执行可能消耗付费代理额度；安装、启动、健康检查都不会替你点击测试。
当前程序验证并发上限是 4000；账号总量使用 SQLite 任务队列，不再受 10000 条的业务上限限制。代理链路测试仍保持每轮总任务 10000 的上限。总任务量不等于可同时并发量。
即使 LimitNOFILE=65535，也不代表 3000 并发必然稳定；它只解决文件描述符基础门槛。仍需从 50/100 并发小流量逐步提升，观察 FD、RSS、CPU、代理供应方限流和上游网络。
是否能稳定达到某个并发，还取决于该主机 FD/内存/CPU、代理入口限流与上游网络。

建议先确认 healthz，再手动做少量测试；需要对比时控制变量：
  - 两端使用同一 ZIP 版本及校验清单、同一目标 URL、同一完成条件。
  - 相同总任务数、并发数、代理池数量；最多尝试次数设为 1，避免重试混淆单次结果。
  - 代理 TTL 同为 60 秒，安全余量同为默认值；在租约仍有效时进行对比。
  - 尽可能控制代理入口池/认证/区域与测试时段；分别新领两池会引入代理质量差异。
  - 同一个 host:port 不一定对应同一个真实出口 IP，不能只靠入口地址认定出口完全一致。
  - 比较原始 HTTP 状态、错误、SOCKS/TLS/首字节/响应头时序、尝试数及 CPU，而不是只看总耗时。
  - status_only 成功仅表示拿到有效 HTTP 2xx 状态，不保证正文完整；sample_body 的读取错误应保留。

国外主机仍有 EOF/reset，不能仅凭“主机在国外”就推断是 Go bug；也不能先排除本机实现。
不同入口池、租约剩余时间、供应商并发限制、目标限流与时段都是可能混淆项。
保留同版本、同参数、可定位阶段的证据后，再区分本机超时/取消与代理或目标主动关闭。
不要为排查而关闭系统安全配置、跳过证书验证或公开带秘密的环境文件。

验证范围：本机仅完成交叉编译（cross-build）、ELF 文件和 shell 脚本的离线核验，尚未在目标 Linux 主机远程实装；不声明目标主机 healthz 或真实代理测试已通过。
