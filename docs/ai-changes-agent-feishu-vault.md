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

## 验证范围

- `internal/secureinput/session_test.go`：覆盖安全响应头、CSP nonce、XSS 转义、Host DNS Rebinding 拒绝、Origin/Sec-Fetch-Site/Content-Type/CSRF 拒绝、字节上限、One-Shot 防重放、可重试校验、取消与超时。
- `internal/api/agent_feishu_test.go`、`internal/api/vault_test.go`：覆盖协议路由、动作头、隔离 `?appRole=` 与 `X-Dry-Run`、409 版本冲突与凭据错误脱敏。
- `cmd/agent_channel_feishu_test.go`、`cmd/agent_vault_test.go`：覆盖飞书注册轮询/同步/策略更新/启停/凭据安全页、保险箱完整 CRUD/物理 Beta `appID` 解析/真实 `127.0.0.1` 网页提交闭环/无 reveal 命令/`SilenceUsage` 与离线安全校验。
- 全量门禁：`go vet ./...`、`go test -race -count=1 ./...`、`golangci-lint run ./...`、`node --test "npm/*.test.js"`、跨平台编译及 Dev 真实环境端到端验收。
