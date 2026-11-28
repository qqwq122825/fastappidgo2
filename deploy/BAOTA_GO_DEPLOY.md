# 宝塔 Go 图形化部署记录

## 当前部署状态

- 部署方式：宝塔面板 **Go 项目**图形化托管。
- 宝塔项目名称：`fastgo2`。
- Go SDK：`go1.27.4`。
- 远程访问地址：<http://69.30.245.10:50149/>。
- 部署分支：`main`。
- 当前部署提交：`ef5f7c9c1b205774317143b995c642a50f2d01c2`。
- Git 源码目录：`/www/wwwroot/fastgo2/source`。
- 服务可执行文件：`/www/wwwroot/fastgo2/proxyweb-gui`。
- 服务端口：`50149`。
- 运行用户：`root`。
- 宝塔项目状态：已开启，并启用开机自动启动。
- 进程 FD 软限制：`65535`。
- 代理配置可以从远程控制台的同源页面保存或删除，不再限制必须通过本机地址操作。
- 旧的 `systemd fastgo2` 服务已停用，避免与宝塔项目重复启动并抢占端口。

## 宝塔项目配置

### 项目执行文件

```text
/www/wwwroot/fastgo2/proxyweb-gui
```

### 执行命令

```bash
bash -c 'ulimit -n 65535; exec /www/wwwroot/fastgo2/proxyweb-gui -addr 0.0.0.0:50149'
```

此命令在启动 Go 服务前将文件描述符软限制设置为 `65535`，用于支持较高并发。

## 后续更新流程

后续不再手动上传源码文件，统一从 GitHub 拉取 `main` 分支并重新构建：

```bash
cd /www/wwwroot/fastgo2/source
git pull --ff-only
/usr/local/btgojdk/go1.27.4/bin/go build \
  -o ../proxyweb-gui ./cmd/server
```

构建完成后，在宝塔面板执行：

1. 打开 **网站**。
2. 进入 **Go项目**。
3. 找到项目 `fastgo2`。
4. 点击 **设置**。
5. 打开 **服务状态**。
6. 点击 **重启**并确认。

## 部署验收结果

- 宝塔 Go 项目显示“开启”。
- `50149` 端口由 `proxyweb-gui` 监听。
- 远程页面显示“Go 服务已连接”。
- 服务仍使用 `/www/wwwroot/fastgo2` 作为工作目录，原有 SQLite、设备和账号文件未迁移或丢失。
- 页面读取到本地持久化设备：可用 `10`、空闲 `10`、已注册 `10`、使用中 `0`、注册中 `0`。
- 进程 `/proc/<PID>/limits` 中 `Max open files` 的软、硬限制均为 `65535`。
- 页面资源状态显示“进程 FD 软限制 65,535”。
- 服务器源码 HEAD 为：`ef5f7c9c1b205774317143b995c642a50f2d01c2`。
- 旧 `systemd fastgo2` 状态为 `disabled`。

## 面板异常说明

安装 Go SDK 时出现过以下宝塔面板异常：

```text
requests.exceptions.ChunkedEncodingError
BrokenPipeError: [Errno 32] Broken pipe
```

这是宝塔面板请求 Go SDK 列表时的临时连接异常，不是 `fastgo2` 的 Go 服务错误。重新进入 SDK 版本管理后，`go1.27.4` 已成功安装并启用。

## 回退方式

如需临时回退到旧的 systemd 服务：

1. 先在宝塔 **Go项目 → fastgo2 → 服务状态**中停止当前项目。
2. 确认端口已经释放：

   ```bash
   ss -lntp | grep 50149 || echo PORT_FREE
   ```

3. 重新启用旧服务：

   ```bash
   systemctl enable --now fastgo2
   ```

回退前应确认旧二进制仍位于 `/www/wwwroot/fastgo2/proxyweb`。
