# Agent 配置与 Skill 管理变更说明

## #7441 助手清单导出

`agent export --manifest` 复用 `Make.Agent` 和现有脱敏流程，保留已核对的应用标识、助手键、名称和插件版本，导出前执行清单校验。默认扁平格式保持原样。YAML 与 JSON 往返测试覆盖原助手无差异、修改键和关闭网页渠道后预演新增、敏感字段剔除及高精度数值保真。

## 功能范围

- **控制面传输与安全边界**：统一 Agent 控制面的实际环境 `appKey` 解析、Agent 接口 16 MiB 响应上限（不影响既有 Meta/Data/Integration 大响应）及结构化错误脱敏；`--debug` 隐藏所有凭据头并在 Agent 路径隐藏请求与响应正文；Make HTTP 请求（含 `configure verify`、Repo API）通过 `doHTTP` 统一校验可信源并禁止自动重定向，Git 推送/拉取单独经 `ValidateGitCloneURL` 与 go-git `NoFollowRedirects` 禁止首次及后续重定向并脱敏传输错误中的敏感 URL。
- **协议对齐**：严格使用 `MakeService.CreateResource / GetResource / ListResources / UpdateResource / DeleteResource / StatusResource` 六个标准动作；仅在 OpenAPI 声明了能力协商的 `/agent/v1/plugin` 与 `/agent/v1/plugin/file` 携带 `X-Make-Agent-Capabilities: plugin-package-v1`，`/agent`、`/agent/plugin-binding`、`/model`、`/runtime` 零新增请求头，且所有 Agent 请求不继承 `X-Dry-Run` 与 `?appRole=`。
- **Agent 命令式管理**：支持按字段增量更新、基于 `configVersion.id` 的乐观锁前置条件、只读检查（`agent doctor`）、移除只读及敏感字段的配置导出（`agent export`）、单绑定增删改启停核验（`agent binding`）与渠道状态只读查看（`agent channel`）。
- **应用级 Skill 生命周期**：本地打包前逐级拒绝父目录与包内符号链接、统一扫描明文凭据并校验路径/入口/单文件/整包与压缩率上限；发布先走只读预检并核验能力回显与候选摘要，确认提交后按 `requestId` 回读核验；下载先核验整包 `manifestDigest`、入口文件及逐文件 SHA-256，再于同文件系统暂存并原子替换（macOS/Linux 优先使用目录交换，不支持时降级为可回滚重命名，并用 `os.SameFile` 禁止覆盖当前工作目录或其祖先）。
- **内置操作指南**：由 `internal/skillcontent` 提供。未调整 `skills` 子模块指针，未引入私有 Go 模块依赖，未改动应用 `promote` 或本地聊天路径。

## 与旧版 Agent 命令的行为与输出变化

以下变化随新版 Agent 控制面协议引入，脚本调用方升级时需同步适配：

- `agent plugin list` 现需要通过 `--app` 或本地工程上下文指定所属应用作用域。
- `agent list` 表格列将 `MODEL` 调整为 `VERSION`；Agent JSON 不再包含顶层 `modelKey`，模型配置统一由 `make_model` 插件绑定表达。
- 插件目录响应结构切换为新版应用级插件投影（不再包含旧版 `capabilities` 字段）。
- `agent create` 不再强制指定默认 runtime，默认由服务端根据应用选择。

## 关键修复与加固

- Agent 请求与既有 Meta/Data/Repo 彻底隔离 `appRole` 与 `X-Dry-Run`；目录接口（`model`/`runtime`）统一使用结构化错误和凭据脱敏。
- 允许无内容变化更新沿用原版本，创建仍要求正版本号；发布及状态回读同时核验 `requestId`、插件身份、版本与 `manifestDigest`。
- 保留字段校验可读错误消息，同时在错误消息、reason 与结构化 details 中过滤 Bearer、凭据赋值、长 Base64、JWT 与私钥块；JSON 错误输出保留 `stage`、`resourceKey`、`requestId`、`pluginKey`、`version` 以便发布或落盘异常时恢复排查。
- 统一命令式（`--prompt`、`--prompt-file`、`--config-json`、`--plugins-json`、`skill push`）与声明式输入的明文凭据前置检查及有界常规文件读取。

## 验证范围

- `internal/api/agent_contract_test.go` 基于公开契约快照校验全部公开动作的请求/响应 Schema 与逐路径请求头白名单。
- 传输与命令单测覆盖跨源/回环凭据覆写拦截、`configure verify`、Repo/Git `cloneUrl` 校验、真实 go-git 首次重定向拦截与敏感 URL 脱敏、同源跨路径重定向拒绝、大响应兼容性、路径符号链接拒绝、逻辑 `$PWD` 祖先保护、暂存目录身份校验、明文凭据零外发、目录交换降级回滚以及帮助示例解析。
- 常规校验命令：`go vet ./...`、`go test -race -count=1 ./...`、`golangci-lint run ./...` 及 `darwin/linux/windows` 交叉编译。
- **验证边界**：上述自动测试均为本地进程内模拟/契约校验及跨平台编译验证，不替代真实线上环境联调与原生 Windows 主机上的运行时验证（如 Windows 文件共享锁与目录重命名行为）。
