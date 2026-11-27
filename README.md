# 本地控制台界面与配置修复补丁

这是本次修复的补丁包，**不是可独立运行的完整账号验证服务**。不包含第三方批量账号密码验证、设备注册或代理轮换核心，也不包含真实账号、代理密钥或设备运行数据。

## 本次修复

- “其他”可展开查看已有状态的名称、原始代码和数量，并筛选对应记录；不把所有“其他”当成错误，不推断未知结果。
- 长说明可展开，刷新快照保留展开状态；类别计数变化不重建用户正在操作的筛选控件。
- 代理来源显式保存到本机私有配置文件，刷新页面或重启服务后输入框可留空；不使用浏览器存储保存密钥。文件0600，目录0700，接口不返回已保存明文。
- 保存、删除和迟到的配置响应不会互相覆盖；写接口限制本机同源。

## 应用与验证

补丁以用户当前交付源码为基准，不适用于最初的proxy-only旧源码。在目标源码副本根目录执行：

```sh
git apply --check /ABSOLUTE/PATH/patches/console-usability.patch
git apply /ABSOLUTE/PATH/patches/console-usability.patch
node scripts/ui_observability_test.cjs /ABSOLUTE/PATH/TO/SOURCE_COPY
go test -race ./...
go vet ./...
```

UI检查为15项纯离线fixture；另有本地代理设置的httptest。没有调用真实账号接口、真实代理或启动验证任务。本次仅改善本地展示与设置，不调整请求吞吐、验证并发或身份校验行为。
