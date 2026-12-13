# internal/notifier/
> L2 | 父级: /CLAUDE.md

## 成员清单
- `notice.go`: Update 定义 JSON 字段 current、latest、url、command、message。active 原子指向当前命令，Pending() 供 JSON 出口读取，SetPendingForTest 注入已完成的检查。
- `cache.go`: RecordLatest 供自动刷新、update --check 和无版本参数的 update 写入 <config.Dir>/update-check.json。按通道保存 checked_at、latest_version、html_url 和 channel。readCache 缺失返回零值，writeCache 用临时文件原子替换，cleanStaleTemps 清扫一小时前的孤儿临时文件。
- `cache_test.go`: 覆盖缓存往返 / 缺失零值 / 过期判定，用 MAKE_CLI_CONFIG_DIR 隔离文件系统
- `decision.go`: notifierEnabled 按环境变量、配置、默认开启的顺序解析。shouldCheck 排除 CI、空命令、version/update/help/completion 和通道不匹配的构建。versionInChannel 校验基准标签，stable 接受正式版，beta 另接受 beta.N。pendingUpdate 按基准标签比较并保留完整构建号。renderNotice 输出版本行与升级命令。
- `decision_test.go`: 覆盖开关、通道、静默场景、git describe 构建与基准版本的比较、JSON 字段和终端提示。
- `decision_trim_test.go`: 覆盖 notifierEnabled 对 env 值做 TrimSpace —— 带首尾空白的开关值仍被正确解析
- `notifier.go`: Start 在命令执行前读取同通道缓存。缓存过期或通道不符时，refresh 在后台查询 GitHub，失败时保留同通道的已知版本并记录检查时间。result 通过 sync.Once 让 Pending 与 Finish 共用一次限时等待。Finish 只向 TTY 的 stderr 输出。
- `notifier_test.go`: 覆盖刷新、跳过、通道切换、CI 和配置静默、TTY 渲染，用 testing/synctest 验证超时只等待一次。
- `backoff_test.go`: 覆盖请求失败时的退避、同通道版本保留、跨通道结果丢弃及孤儿临时文件清理。

## 关键常量
checkInterval=24h · finishDeadline=1s · staleTempAge=1h · envEnable=MAKE_CLI_UPDATE_NOTIFIER · updateCommand="makecli update"

## 接入点
cmd.Execute 在执行命令前调用 Start，命令成功后调用 Finish。cmd/output.go 在写入 JSON 对象前读取 Pending()，把 `_notice.update` 放在末尾。超时则使用已知结果。cmd/update.go 手动查询成功后调用 RecordLatest，下一次命令直接读取新版本。

[PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
