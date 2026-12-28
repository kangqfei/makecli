# Agent 飞书群聊配置与保险箱 CLI 变更说明

## 功能范围

- **本机 `127.0.0.1` 一次性安全输入页（`internal/secureinput`）**：
  - 仅监听 IPv4 回环 `127.0.0.1:0` 随机端口，校验回环来源、`Host` 精确匹配（防 DNS Rebinding）、`Origin` / `Sec-Fetch-Site` 同源、`Content-Type: application/json`、路径随机 `sessionToken` + 请求头随机 `X-CSRF-Token` 双令牌校验，以及每响应随机 CSP nonce、`Cache-Control: no-store`、`Referrer-Policy: no-referrer`、`X-Frame-Options: DENY` 全套安全头。
  - 页面展示与终端一致的 6 位核对码、实时倒计时、生产环境警示横幅、操作上下文摘要（所有动态文本经 `html/template` 转义）、密码显隐切换与 UTF-8 实时字节计数；支持网页端主动取消、超时自动销毁、回调直连后端提交（可重试输入校验错误，提交成功后清空页面 DOM 并展示脱敏回执、关闭监听并清零内存缓冲）。
- **飞书群聊全流程管理（`makecli agent channel feishu`）**：
  - 对接 `/api/make/agent/v1/feishu-registration{,/provision,/credential}` 与 `/api/make/agent/v1/agent/plugin-binding`。
  - 支持 `feishu register`（扫码一键创建/补权限并轮询至终态，支持 `--no-wait` 与 `--session-id` 断点续跑、可用范围 `all|partial`、群消息捕获模式 `trigger_only|continuous`、调用身份 `message_requester|fixed_agent_member`）、`feishu sync`（刷新审批发布态或续跑 `pending_config`）、`feishu config`（保留既有密钥更新非敏感群聊策略）、`feishu credential`（通过本机 `127.0.0.1` 安全输入页更新自建飞书应用密钥或手动首次绑定自建飞书应用）。
  - 放开 `agent channel enable/disable --channel feishu`，仅允许操作已有 `channel_feishu` 绑定并带配置版本保护。
- **Agent 保险箱管理（`makecli agent vault`）**：
  - 对接 `POST /api/make/secret/v1/vault`（`Vault.ListCredentials / GetCredential / CreateCredential / ReplaceCredential / DeleteCredential / ListMyAuthorizations / RevokeMyAuthorization`），永不封装 `Vault.RevealCredentialField`。
  - 通过 `Meta.GetApp` 精确解析目标物理环境的 `appId`、`appKey` 与 `appRole`（区分 Beta/Prod 真实实例 ID）。
  - 支持 `list`、`get`、`create`、`replace`（版本号乐观锁）、`delete` 及员工自助 `my-auth list`/`revoke`；`create`/`replace` 默认经本机 `127.0.0.1` 安全输入页采集 `secret` 或 `account_password` 密值，另提供 `--input stdin` 管道模式，拒绝明文参数、拒绝凭据进入元数据字段并强制隐藏 debug 正文与脱敏错误。
- **体验与内置指南完善**：
  - `cmd/agent.go` 对所有 Agent 管理与目录子命令递归设置 `SilenceUsage = true`，避免校验或 409 错误刷屏帮助文本。
  - 更新内嵌操作指南 `internal/skillcontent/agent-management.md` 与 `skills read makecli` 入口摘要，使 Coding Agent 可通过自然语言串联完成 Agent 创建、模型选择、提示词配置、飞书群聊配置与保险箱凭据管理。

## Review 修复与加固（Wave A → C）

- **数据正确性与安全输入页加固（Wave A）**：
  - `vault replace` 前置拦截 `connector_bound`、`mcp_oauth` 与 `targetKey` 以 `slot:` 开头的工作负载受管记录，引导通过连接器重授权或对应工作负载轮换，移除页面对所有引用保持不变的绝对承诺。
  - 将插件整数 `--version` / `--expected-version` 校验移出共享 `cmd/agent_target.go` 预检，交由各插件/Skill 命令显式校验，修复 `vault replace --version`（`int64`）被 `pflag.GetInt` 误拒的问题；显式版本不符前置返回 409，服务端 409 不自动重试。
  - `vault delete --yes` 直接调用 `Vault.DeleteCredential`，交互模式在活动 GET 返回 404 时仍允许按 `connectionId` 确认重试，对齐后端先下线后重试清理 OpenBao 的幂等删除契约。
  - 新建/轮换/删除与脱敏回执清晰区分物理定位应用与真实三层作用域（`APP_SHARED` / `TENANT_SHARED` / `USER_PERSONAL`），并对跨应用/跨环境影响做显式提示；修复 `resolveVaultScope` 原始 `appRole` 校验、`providerId` 小写归一化、`--kind secret --input stdin --username` 冲突拦截、`my-auth` 更新检查、`OpenBrowser` 异步进程回收、`VaultError` 结构化 JSON 输出与空 `data`/轮换版本递增校验。
  - `internal/secureinput/session.go` 通过 `http.Server.BaseContext` 继承会话取消与超时，为 `PatchBinding` 新增 `PatchBindingContext`，并在 `stateSubmitting` 遇到中断/超时时短窗收敛区分明确成功、明确业务错与 `ErrSubmitOutcomeUnknown`（优雅关闭失败降级 `server.Close()`）；保留经评审确认的每会话独立 `sync.Mutex`（仅保护状态机与计数，不跨网络 I/O）。
  - `internal/secureinput/page.go` 将“去除首尾换行”与“去除首尾空白”分离（保留空格）、离开多行粘贴后准确还原普通字段 `type="text"` 与密码显隐状态、严格按 `resp.ok && data.ok && data.cancelled === true` 判定取消成功（409/410/断网不再误报取消）、改用绝对截止时间计算倒计时并调整内存保证措辞为可验证表述。
- **飞书契约与流程收口（Wave B）**：
  - 补齐 `StartResponse` / `PollResponse` 的 6 个组织预检字段（`qrVerificationUrl` / `precheckEnabled` / `expectedOrgName` / `precheckStatus` / `precheckMismatchOrg` / `precheckMismatchCount`），启用预检时优先打开 `qrVerificationUrl` 并在等待期间按变化输出跨组织提示。
  - `feishu register` 区分首次创建、显式替换（`--replace` / `--replacing-app-id`）与 `upgrade_scopes`（拒绝创建策略参数且不发默认策略），用 `Flags().Changed("session-id")` 校验续跑与参数互斥；轮询错误/超时/中断统一保留 `sessionId` 续跑指引与退出码 124/130，并区分 `app_id_mismatch`。
  - `feishu credential` 打开表单前一次性解析首次手动绑定 vs 已有绑定更新：首次启用按后端 `Complete()` 动态标记必填项（`appSecret` / `encryptKey` / `verificationToken`，`fixed_agent_member` 另含 `agentToken`）并前置 `guardRevision`；已有绑定拒绝混传 `--app-id` 或策略参数，存量缺省 `invocationMode` 对齐后端回退 `fixed_agent_member`；表单字段与参数长度严格对齐 OpenAPI（`botName` 120、`botDesc` 300、密钥 512、`agentToken` 2048，成员/部门 ID 严格 `int64`）。
  - `feishu config` 仅改 `--enabled` 时省略 `config` 字段，`--dry-run` 返回脱敏非敏感策略投影（`feishuConfigReport`）。
  - 新增离线 OpenAPI 快照 [console.feishu.openapi.json](file:///Users/edy/Documents/Make/makecli/internal/api/testdata/console.feishu.openapi.json) 与 `TestFeishuContractSchemas` 离线 Schema 校验（备注：后端 `/feishu-registration*` 当前声明 `x-make-audience: console`，待后端正式同步放开 CLI 受众后升级入公共契约套件）。
- **二轮复审收口加固**：
  - 飞书凭据与单绑定错误脱敏升级为 `redactAgentSecretError`（克隆并递归脱敏 `*api.AgentError` 的 `Message` 与 `Data`），保证普通文本与 `--output json` 出口均零明文泄露。
  - `internal/secureinput/session.go` 将提交前上下文检查与 `submitStarted` 合并在同一状态锁内，并将独立远端超时、连接断开（EOF/timeout/canceled）统一归类为 `ErrSubmitOutcomeUnknown`（HTTP `504 submit_outcome_unknown`），避免把结果未知的在途中断误报为普通失败；`page.go` 将“提交中”与“已关闭”UI 状态分离，提交中禁用动态辅助/显隐按钮，终态/超时隐藏加载动画。
  - 飞书安全输入回调按 `TrimSpace` 规范化值执行必填与 `RequireAny` 校验（纯空白返回可重试 `ValidationError`，保留保险箱对原始空格的支持）；`feishu register --replace` 对未显式传入的策略参数默认继承已有绑定配置；轮询错误经 `commandErrorContext` 保留 `sessionId` 与 `recoveryHint` 到 JSON 错误出口。
  - 保险箱列表接口拒绝缺少 `items` 键的空对象 `{}`，`vault create` 禁止 `--target-key` 使用工作负载保留前缀 `slot:`，根 `CLAUDE.md` 同步调整缓冲清理表述；测试移除 `waveTransport` 非主 goroutine `t.Fatal` 并自动从 `agent-management.md` 解析执行全部 26 条渠道/保险箱示例。
- **三轮复审边界收口**：
  - `feishu register` / `config` / `credential` 新增 `validateExplicitScopeFlags`，传入 `--member-ids`、`--department-ids` 或 `--include-subdepartments` 时强制显式指定 `--availability partial`，彻底消除 `--replace` 搭配 partial 附属参数时默认落回 `availability=all` 的扩权风险；`--replace --with-agent-token` 支持在省略 `--invocation-mode` 时继承已有 `fixed_agent_member` 模式并在非固定身份绑定上前拦截。
  - `internal/secureinput/session.go` 将 `http.Server.WriteTimeout` 调整为 `45s` 并为 `onSubmit` 注入 `35s` 上限（严格高于远端 30s HTTP 超时），保证远端超时后有充足写回窗口向浏览器输出 `504 submit_outcome_unknown`；同时收敛 `Run` 的 `doneCh` 分支确保会话中止在途错误稳定保留 `ErrCancelled`/`ErrTimedOut`；`page.go` 在提交断连（`catch`）时立即清理计时器、清空已显露明文密码、恢复 `type="password"` 并关闭页面防二次提交。
- **四轮全量复审安全与边界收口**：
  - `internal/secureinput/page.go` 移除 `resp.json().catch(() => ({}))` 吞错，仅允许显式 `422 validation_error` 保留输入重试；响应正文中断、截断 JSON 或其他异常响应一律立即清屏、恢复密码遮罩、停表并锁死表单。
  - `internal/secureinput/session.go` + `page.go` 强化无脚本安全降级：CSP `form-action` 收紧为 `'none'`、表单显式 `method="post"`、`<input>` 移除 HTML `name` 改为 `data-field` 且控件默认 `disabled` 配合 `<noscript>` 提示，仅在 JS 注册拦截器后开放交互；`isAmbiguousSubmitError` 细化区分建连前 `dial` 失败与发包后 `ECONNRESET`/`EPIPE`/读写入中断，并统一 `failOrReopen` 在状态锁内判别 `runCtx.Err()` 消除校验失败与取消交错竞态。
  - `cmd/agent_vault.go` 拒绝 `--input stdin` 在开启回显的真实交互 TTY 中直接录入密值，明确引导使用管道/重定向或默认 `127.0.0.1` 安全输入页；`cmd/agent_channel_feishu.go`、`cmd/agent_channel.go` 与 `internal/api/agent_feishu.go` 同步收口配置范围提示顺序、重复飞书绑定错误区分及 `UpdateFeishuCredentials` `syncedToFeishu` 必填字段校验。
- **五轮终审最终收口**：
  - `internal/api` 新增 `AmbiguousResponseError`（实现 `secureinput.AmbiguousOutcomeError` 行为接口），对响应正文读取中断（含 HTTP/2 响应头后 `RST_STREAM`）及 HTTP 200 成功码但回执畸形/缺关键字段的场景显式归类为结果未知；`internal/secureinput/session.go` 将 `AmbiguousOutcomeError` 判定与建连前 `dial`/`DNSError` 排除提前至底层错误判断之前，避免建连阶段 reset/timeout 误报结果未知。
  - `internal/secureinput/page.go` 将取消按钮在网络断连、响应正文中断、截断 JSON 及未确认回执下统一收敛为清屏、恢复遮罩、停表并锁死表单（保留 `409 submit_in_progress` 独立语义），并将共享 `<noscript>` 文案修正为通用浏览器启用脚本提示；补齐真实 HTTP/2 `RST_STREAM`、取消断连矩阵与基于服务端同步点的 T-03 回归测试。
- **六轮终审边界最终收口**：
  - `internal/api/agent_transport.go` 与 `internal/api/vault.go` 将 HTTP 2xx 畸形 JSON / `{}` / `null` / 缺少业务 `code` 统一包装为 `AmbiguousResponseError`，并为 `*AgentError` 与 `*VaultError` 实现 `DefiniteSubmitOutcome()`；`internal/api/agent_feishu.go` 补齐 `StartFeishuRegistration` 的 `expiresIn` / `pollInterval` 必填存在性校验。
  - `internal/secureinput/page.go` 严格以 `resp.status === 409 && data.code === "submit_in_progress"` 界定取消保留分支，拒绝数组响应并在全部未确认取消关闭提示中保留“取消结果未知”；`session.go` 新增 `DefiniteOutcomeError` 优先判定并收紧 HTTP/2 流错误正则，将 T-03 同步点移至完整读体与校验之后以直接验证提交前取消守卫返回 `410 session_expired`。
- **七轮终审收口（httptrace 传输阶段归类）**：
  - `internal/api/client.go` 通过 `net/http/httptrace` 追踪 `WroteHeaders`/`WroteRequest`，对请求发出后发生的任意传输/HTTP/2 响应帧错误（如 `http2: frame too large`）自动包装为 `AmbiguousResponseError`（排除明确重定向拒绝与建连前失败）；`internal/secureinput/session.go` 同步补齐 `http2:` 前缀兜底并保持 `DefiniteOutcomeError` 与 DNS/dial 优先。
  - `cmd/agent_binding.go` 将 `validatePluginVersionFlag` 与版本策略校验前移至 `--config-json` 读取之前，避免非法 `--version` 阻塞等待 stdin；`internal/api/agent_feishu.go` 补充 `expiresIn` / `pollInterval` 非负约束（拒绝负数、接受显式 0）。
- **八轮终审三态模型收口**：
  - `internal/api/client.go`、`agent_transport.go`、`vault.go` 与 `secret.go` 补齐网关 HTTP 502/504（HTML、空正文及网关 JSON 回执）的 `AmbiguousResponseError` 归类并在结构化错误脱敏后完整保留外层标记（明确 401/403/409 拒绝维持确定失败）。
  - `internal/secureinput/session.go` 优先排除发包前 TLS 握手超时与 HTTP/2 发包前建连/请求头超限错误；`internal/api/agent_feishu.go` 补充 `PollFeishuRegistration` 的 `pollInterval` / `precheckMismatchCount` 非负校验；`cmd/agent_channel_feishu.go` 自动打开远端飞书扫码链接前校验必须为无 userinfo 的 HTTPS 地址。
- **九轮终审 CLI 输出层与脱敏收口**：
  - `cmd/errors.go`、`cmd/agent_vault.go` 与 `internal/api/vault.go` 贯通 Web 与 Vault `--input stdin` 写入错误出口：`VaultError` 保留真实 `HTTPStatus`，`reportExecuteError` 对 `ErrSubmitOutcomeUnknown` 在 JSON 出口显式输出 `outcome: "unknown"`、`httpStatus` 与 `recoveryHint`（文本出口附加核对提示），同时保持普通读查询与明确 409/401/403 拒绝不误标。
  - `internal/api/client.go` 新增 `PreSendError`（实现 `DefiniteSubmitOutcome()`）在凭据脱敏前标记发包前失败，`session.go` 同步检查解包后 `*url.Error`；`agent_feishu.go` 用 `optionalNonNegInt` 拒绝 `Poll` 可选整数字段的显式 `null`；`cmd/agent_channel_feishu.go` 在打印和输出前即对异常扫码链接做脱敏与同一规范化校验。
- **十轮终审元数据与回归收口**：
  - `internal/api/client.go`、`agent_transport.go`、`vault.go`、`secret.go` 与 `cmd/errors.go` 为 `AmbiguousResponseError` 保留真实 `HTTPStatus`，在响应读体失败、畸形非 JSON 网关响应（504 HTML / 502 空正文）及缺 `code` 响应下透传真实状态而不伪造 `code`；修正网关 502/504 优先于共享 `990300403` 鉴权探针、无 `code` 的 4xx JSON 保持确定失败，并在 Web Vault 与飞书写入命令边界统一补齐 `stage`。
  - `internal/api/agent_feishu.go` 在 `feishuRegistrationPollWire` 及返回映射中补回 `CanAutoSyncConfig` 并补充 `completed` 契约样例；`cmd/agent_vault.go` 与 `cmd/errors.go` 按真实 `category`、操作类型（创建用 `vault list --category <cat> --all`、轮换用 `vault get <connId> --category <cat>`）及非默认 `--context` / `--profile` 生成精确恢复核对指令。
- **beta.6 实测体验优化与复审收口**：
  - `cmd/errors.go`、`cmd/agent_vault.go` 与 `cmd/agent_channel_feishu.go` 统一强化终端内联清理（清除 ANSI CSI/OSC、8 位 C1 CSI、控制字符、Unicode 行/段分隔符 U+2028/U+2029 与 BiDi 格式符 `unicode.Cf`），覆盖扫码启动、等待预检不匹配、`--no-wait` 表格、终态错误（`expired`/`denied`/`tenant_mismatch`/`app_id_mismatch`）以及 `completed`/`sync`/`credential` 表格与步骤详情；恢复指引参数使用 POSIX 安全引用 `shellQuoteArg`，并显式识别 `MAKE_CLI_CONTEXT` 环境变量，保留 `--context` / `--profile`（不拼入 token/凭据）。
  - `feishu register` 终端扫码输出新增 `formatFeishuLaunchTip`，显式提醒优先手机飞书扫码或确保浏览器 `open.feishu.cn` 与桌面飞书客户端均切换到同一正式企业。
  - `internal/skillcontent/reader.go` 将 `makecli/SKILL.md` 去重升级为遵循 CommonMark 规则的 `hasMarkdownH2`（跳过围栏/缩进代码块、归一化空白与大小写、排除 H3/正文/后缀误判）；`internal/skillcontent/agent-management.md` 同步分阶段 YAML 安全示例、统一远端 `--context "$CTX" --profile "$PROFILE"` 与写操作 `--expected-version-id "$REV"`，并使用中立示例域名。

## 验证范围

- `internal/secureinput/session_test.go` + `page_js_test.go`：覆盖安全响应头、CSP nonce、XSS 转义、Host/Origin/Sec-Fetch-Site/Content-Type/CSRF 拒绝、字节/字符上限、One-Shot 与真实并发双提交、提交中取消、父上下文/超时在途传播、第 5 次校验终止，以及 Node.js 真实执行渲染 `<script>` 的 DOM 行为验证。
- `internal/api/agent_feishu_test.go`、`internal/api/vault_test.go`：覆盖 4 组飞书接口离线 JSON Schema 校验、组织预检 6 字段、`PatchBindingContext` 取消与脱敏、保险箱 401/403/404/409/503 错误矩阵、空 `data` 拒绝与轮换版本递增校验。
- `cmd/agent_channel_feishu_test.go`、`cmd/agent_vault_test.go`、`cmd/errors_test.go`：覆盖真实 `--input stdin` 全边界矩阵、显式 `--version` 乐观锁与 409 不重试、`connector_bound`/工作负载拦截、`delete` 404 清理重试、三层作用域提示、飞书 4 模式意图与状态机、内嵌文档示例 Cobra 可执行契约及 `VaultError` JSON / 退出码 124/130。
- 全量门禁：`go vet ./...`、`go test -race -count=1 ./...`、`golangci-lint run ./...`、`node --test "npm/*.test.js"`、跨平台编译及 Dev 真实环境端到端验收。

## 2026-12-24 绑定状态校验与保险箱操作边界

从 704d8ed19339290f5dc993428344c65f0f7c1b97 的公开与控制台 OpenAPI 核对并抽取 PluginBindingStatus、ChannelCapabilities 和 PluginChannelEndpoint。响应先按内嵌契约校验再解码，拒收未知字段、非法枚举和非法日期，错误不回显内容。飞书草稿测试使用合法 pending 状态，带控制字符的枚举改由契约拒收测试覆盖。保险箱客户端只允许元数据、写删轮换和本人授权操作，禁止明文回看。
