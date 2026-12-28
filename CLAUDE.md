# makecli - qfeius 的命令行工具
Go 1.25.8 + github.com/spf13/cobra + github.com/go-git/go-git/v5（app init/create/deploy 纯 Go 操作 git，不 shell-out，二进制自包含；deploy 只推送已提交状态，Beta 就绪后应用运行配置，提交时机交还用户）+ charm.land/huh/v2（app delete 删除确认交互表单；go directive 因其要求顶到 1.25.8，需 ≥1.25.8 工具链构建）

<directory>

- `.agents/skills/ship/` - 团队发布技能，随仓库分发，仅供维护者使用。

- `agents/` - 脚手架模板文件（CLAUDE.md.tmpl / AGENTS.md.tmpl 由 app create 写出；gitignore.tmpl 是 .gitignore 期望清单单一真相源，由 cmd/git ensureGitignore 增量补齐），.tmpl 后缀避开 GEB L2 撞名，通过 embed.FS 编译进二进制
- `cmd/` - Cobra 子命令层（root（全局 --profile / --access-token / --meta-server-url / --context；代码仓库主机无 flag 级、只走 $MAKE_REPO_SERVER_URL > profile > 内置地址；覆盖类 flag 三级可配置来源同构 flag > $MAKE_<KEY> 环境变量 > profile 文件，主机地址再以 context 内置地址兜底，收口 client.go resolveAccessToken / metaServerURL / repoServerURL；词汇约定：context = 连哪套 Make 后端 dev/test/production，environment 只指 app 的 beta/production 部署环境）、version、configure[token/config/set/get/verify/resolve]（只管 profile 段）、settings[set/get/list]（只管 [settings] 全局段：context / channel / role / check-for-updates，settingKeys 表驱动，命令面与 INI 段 1:1；configure 收到全局键报错指路不转发）、context[list/use/show]（对标 docker context：内置 preset 无 create/rm，use 写 [settings] context）、doctor（本地配置体检，默认只读对齐 brew/flutter doctor：可修项标 fixable 指引 --fix，`doctor --fix` 才把旧键 [settings] environment → context 原地搬家，修不了的给 next-step，仍有问题退出码 1；解析链遇旧键只报错指引 doctor --fix，不背兼容包袱）、app[create/init/list/info/delete（--appRole beta|prod|all 必填，始终传 prod key，删除发起后内部查询状态直到终态；all 等 beta 成功再删 prod，失败/超时返回非零退出码）/deploy（本地代码只推 beta）/redeploy（按目标角色最近一次构建的代码原地重建，--status 只读，--wait 固定任务等就绪）/clone（隐藏，deploy 的反向：把 beta 仓库 fetch 回本地并 ff-only 快进，必填 appKey 克隆到 ./<appKey>；与 deploy 共用注册门控与 betaRepoURL 仓库定位）/pull（隐藏，无参，从当前工程 app.yaml 读取身份并更新已有仓库）/variable[add/put/list/delete（runtime 配置管理、put 仅更新已存在变量、列表含密钥元数据、删除普通变量需确认；--appRole beta|prod 默认 beta，--app 优先、缺省读取 app.yaml 定位应用）]/secret[add/put/list/delete（密钥掩码写入、put 仅更新、列表仅元数据、按类型确认删除；固定 runtime，--appRole beta|prod 默认 beta）]/promote（对标 vercel promote：把 beta 当前生效版本发布到 production，输入是服务端 beta 状态而非本地代码，不 push；回执 promoteId 打印给用户，--status 必须显式 --id <promoteId>、CLI 不落盘不猜最近一次；--wait 轮询至终态退出码 0/2/124；production 确认护栏 confirmProductionPromote）]、entity、relation、record[create/import/get/update/delete/list/aggregate（/data/v1/aggregate 声明式 GROUP BY：--group-json 维度、--aggregates-json 指标、--filter WHERE、--aggregate-filter HAVING、--sort-json）]、apply、diff（基线固定 beta：client 带 WithAppRole(RoleBeta)，本地代码经 deploy 只到 beta）、update、skills[list/install（--role user 只装 makecli 并写 [settings] role，--all 全量并清除 role；未设置 role 一切照旧；update 后置同步与 list 的 available 分母都按 role 分流，角色名单表在 internal/skillsync role.go）/update/remove]、schema、integration[ocr]、preflight、login、daemon[隐藏，含 start/stop/restart/status/uninstall launchd 托管子命令]、agent[公开，配置 create/list/info/update/enable/disable/delete/export/doctor，binding 单绑定、channel 渠道、skill 应用包、plugin 目录与文件、runtime/model 目录、隐藏 run 本地运行。--app 使用实际键，工程缺省通过 Meta 选 beta。--model 编译为 make_model，未传 --runtime 由服务端选择]、trace[隐藏，按 --id 与 --days/--hours/--minutes 窗口拼 OpenObserve trace 直达 URL 并开浏览器]）；git.go 收口共享 go-git 原语；jsonflag.go 收口 JSON 型 flag（对齐 lark-cli：命名 = API 字段名 + `-json`，取值三形态 inline | @file | -（stdin），DisallowUnknownFields 严格解码、取值交服务端裁决）
- `internal/api/` - Make Meta/Data/Integration/Agent/Secret Service HTTP 客户端（Client + functional options，X-Make-Target 路由 + 自定义 headers 注入 + WithAppRole 时每请求追加 ?appRole=prod|beta 横切 query（选 App 对中操作哪一半，app delete / diff 消费） + 每请求注入 W3C Traceparent/X-Log-Id + WithDryRun 时注入 X-Dry-Run + `--debug` 请求/响应转储（debug.go：curl -v 风格文本或 `--output json` 时的 {request,response,timing} JSON，形态由 cmd/root PersistentPreRun 落定的 resolvedOutput 决定）（CreateResource 全族写命令 --dry-run 共用：远端跑真实流程但 ROLLBACK 不落库）；Agent 控制面走 /agent/v1/agent、agent/plugin-binding、plugin、plugin/file、runtime、model，dryRun 仅进请求体。凭据头无条件脱敏，Agent 调试只保留正文大小和路由信息；应用变量读写走 /secret/v1/variable（runtime、appRole 隔离，vars 由 apply 同步至 beta）；Meta 操作走 /meta/v1/，Record 操作走 /data/v1/（聚合统计 /data/v1/aggregate，与列表共用 listPage 解码），Integration 操作走 /integration/v1/，构建任务查询走 /build/v1/build（`app deploy --status` 按本地 HEAD commitSha + environment=beta 反查部署进度，`--wait` 轮询至终态、退出码 0/2/124 语义化），部署总览查询走 /deployment/v1/deployment/overview（`app info` 展示双环境部署状态与 URL），应用环境发布走 /console/v1/app-environment/product（CreateResource 发起 beta → production、StatusResource 按 promoteId 查进度，`app promote` 消费），代码仓库操作走独立 host 的 /code/v1/repository（请求带 ?version=<CLI 版本>，服务端据此做强制升级门禁））
- `internal/trace/` - W3C Trace Context 出站头生成（零依赖手写 traceparent v00；进程级 trace-id 单一真相源——每次 CLI 调用一个、全程稳定，X-Log-Id=trace-id 段，parent-id 每请求新生成），被 internal/api 请求咽喉点消费
- `internal/oauth/` - OAuth 登录原语。login 和 whoami 共用单跳发现，优先设备授权并轮询令牌，未发布设备端点时使用动态注册、PKCE 与本地随机端口回调的授权码流程。
- `internal/secureinput/` - 本机 127.0.0.1 一次性安全输入页引擎（防 DNS Rebinding、双随机令牌 session+CSRF、CSP nonce、One-Shot 提交、会话终止即关端口与可控缓冲清理），供保险箱凭据写入/轮换与飞书自建应用凭据更新共用，密值零进入对话与命令行。
- `internal/build/` - 构建元数据（Version/Date，由 ldflags 注入）
- `internal/config/` - 凭证与配置管理（读写 credentials 和 config，INI 格式；默认 ~/.make，可用 $MAKE_CLI_CONFIG_DIR 覆盖）；内建 dev/test/production context preset（后端主机基址 + Agent gateway + OpenObserve 基址，scheme://host 不含路径），全局 [settings] context 选当前 context（旧键 environment 只登记进 Settings.Legacy，MigrateSettings 供 doctor 搬家），URL 解析链 flag > $MAKE_*_SERVER_URL > profile config > context preset（链在 cmd/client.go）；发布通道常量 stable/beta（channel.go），全局 [settings] channel 选通道；Meta/Repo 网关前缀 /api/make 由 cmd 层 withGateway 自动补齐（配置只写主机名）
- `internal/update/` - 自更新引擎（GitHub Releases 查询、下载、原子替换二进制）；CheckLatest 双通道：stable 走 /releases/latest（GitHub 服务端过滤 prerelease），beta 走 /releases 列表取 semver 最高（候选含稳定版，反超自动收敛回 stable）
- `internal/skillsync/` - Make platform skills 安装/同步/清单/删除；与 CLI 共用 [settings] channel：stable → main、beta → beta，channel.go 收口分支及来源 URL；npx 安装覆盖同名 Skill，角色仍只控制范围，GitHub 清单按同一 ref 比对；第三方来源过滤与逐个卸载保持独立。
- `internal/daemon/` - Agent 平台设备接入（隐藏命令 `makecli daemon`）：注册/心跳/claim 轮询驱动本机 coding CLI（claude-code / codex adapter），claim 的 description 身份职责与 instructions 执行要求渲染进 CLI 原生上下文文件，最终答复经 @Name 解析产出结构化 mention 块（互@触发），协议 wire 类型本地镜像线上形状（公开仓库无法 import 私有 agent-contract）；子包 `launchd/` 是 macOS 托管层——把前台形态固化成用户级 LaunchAgent（登录自启 + 退出拉起），供 `daemon start/stop/restart/status` 驱动
- `internal/agent/` - keyless 本地 code agent（隐藏子命令 `makecli agent run`）：默认即 code agent——gateway Provider（llm/gateway.go，OpenAI 兼容 SSE 指向 /v1/chat/completions，平台 token 只开模型门、设备端零厂商 key）+ 七工具注册表（root=cwd）+ 目录信任确认钩子（副作用工具 bash/write/edit 逐次 y/n/a，--approve 免确认）+ 两层循环行式渲染（一次性 -p / 交互 REPL，历史进程内存续）+ REPL 的 `!<cmd>` 本地命令直通（bang.go，对齐 Claude Code：不发起 LLM 请求，直接跑本机 shell，转录进历史；用户亲手敲的命令不过目录信任门控）；--chat-only 退回纯聊天 ChatStream（同样带直通）；内核五子包 core（叶子类型/事件流）、tool（read/write/edit/grep/find/ls/bash + Schema 校验执行器）、llm（StreamFn 流式抽象 + GatewayProvider）、loop（两层循环 + 提示词组装）、trust（目录信任持久化）移植自 github.com/smallnest/pigo（MIT，剥离 compaction/subagent/todo/webfetch）
- `npm/` - npm 分发层（`@qfeius/makecli`）：bin/makecli.js 是主包唯一 JS——用 require.resolve 定位 `@qfeius/makecli-<platform>-<arch>` 子包内的 Go 二进制并 spawnSync 透传；build.js 读 GoReleaser 的 dist/artifacts.json 生成 6 个平台子包（携带二进制、声明 os/cpu）+ 1 个主包（optionalDependencies 精确钉住同版本子包），stdout 按发布顺序输出目录供 release.yml 逐个 `npm publish`；安装时零下载、零 postinstall，镜像与代理全由 npm 自身处理
- `skills/` - git submodule → qfeius/make-platform-skills（超项目钉住 commit、跟踪 main，`make sync` 拉齐，发版前 /ship Step 0 自动 bump 并提交，build/test/vet/lint 均以 sync 为前置；CI/release checkout 开 submodules）；内容单一真相源，本仓库不改其文件；由根包 embed.go 嵌入，geb lint 显式 --exclude
- `internal/skillscan/` - 与 Context 同步的技能文件硬阻断规则、词法分析和回归样例。
- `internal/skillcontent/` - 内嵌 skill 内容的读取层（`makecli skills read <skill>[/<path>]`，对齐 lark-cli skills read）：reader.go Read 作用于任意 fs.FS，解析目标 path 缺省 SKILL.md、目录则列一层、错误自带导航（未知 skill 附嵌入清单 / 未找到附顶层条目）；生产 FS 来自根包 embed.go 经 main.go 注入 cmd.SkillContentFS
- `internal/notifier/` - 自动更新提示。检查开关按 MAKE_CLI_UPDATE_NOTIFIER > [settings] check-for-updates > 默认开解析。按通道缓存 24h，过期或切换通道时后台刷新，手动检查同步缓存。本地构建按 git describe 基准标签比较，展示完整构建号。首次输出最多等待 1s，成功命令在 TTY 的 stderr 末尾提示，JSON 顶层对象追加 `_notice.update{current,latest,url,command,message}` 供 agent 读取。

- `docs/` - 按需求维护中文 AI 变更记录；运行契约和模块职责继续以现有分层文档为准

</directory>

<root>

- `main.go` - 程序入口，注入 cmd.SkillContentFS 后调用 cmd.Execute()
- `embed.go` - go:embed 白名单嵌入 skills/ submodule 的 skills/*/SKILL.md + references/（scripts/ agents/ 不嵌入）；go:embed 不能引用包目录之外的路径，submodule 在仓库根故嵌入点落在根 main 包；embed_test.go 验证真实 FS 及 LF/CRLF 的合法 frontmatter

</root>

<config>

- `app.yaml` - 变量功能手动验收清单，使用 VarTest1020 测试应用；vars 同步 Beta/runtime，requiredSecrets 仅声明名称。
- `go.mod` - 模块声明，module github.com/qfeius/makecli
- `Makefile` - 本地构建脚本（build/test/vet/clean），通过 ldflags 注入版本和日期；test 同时跑 Go 测试与 npm/ 的 node:test，与 CI 门禁一致
- `CHANGELOG.md` - 版本变更记录（Keep a Changelog 格式）；`update --check` 链接指向此文件；发版时由 /ship Step 5 从 git log 重生成并提交回 main
- `.goreleaser.yml` - 发布流水线：多平台构建 + 自动推送 Homebrew Tap
- `.github/workflows/release.yml` - 打 v* tag 时触发 GoReleaser 发布，随后同 job 内 `node npm/build.js` 生成包并逐个 `npm publish`，认证走 npm Trusted Publishing（OIDC，`id-token: write`，无长期 token；7 个包在 npmjs.com 各配 qfeius/makecli + release.yml 的 publisher）；beta tag → dist-tag beta，正式 → latest
- `.github/workflows/ci.yml` - push main / PR 时运行 golangci-lint + vet + test + `node --test "npm/*.test.js"`

</config>

## 发布流程

在仓库中使用 [ship](.agents/skills/ship/SKILL.md)。`$ship` 或 `$ship beta` 发布 Beta，`$ship stable` 发布正式版。首次使用按技能说明配置本地飞书通知群。
```
git tag v1.0.0 && git push origin refs/tags/v1.0.0
→ GitHub Actions 触发 GoReleaser
→ 构建 linux/darwin/windows × amd64/arm64 二进制
→ 推送 formula 到 qfeius/homebrew-makecli
→ npm publish @qfeius/makecli + 6 个平台子包（Trusted Publishing OIDC，自动附 provenance）
```

## 常用命令
```bash
make sync           # 拉齐 skills submodule（build/test/vet/lint 自动前置）
make build          # 构建到 bin/makecli（自动注入版本和日期）
make test           # 运行全部测试
make vet            # 静态检查
make local          # 构建并安装到 ~/.local/bin
```

## 开发纪律（AI Agent 必读）
验证必须**门控**提交——血泪教训，曾三次推送编译失败的代码到 main。

1. **Edit 失败必核实**：返回 "String to replace not found" = 该编辑**未生效**，必须重读文件重做，绝不假设成功后继续。一次静默失败的 import/调用点替换就会让整包 build red。
2. **改 Go 代码后先验证再提交**：单独跑 `make vet && make test`（+ `golangci-lint run ./...`），**确认 exit 0** 才进入 `git commit` / `git push`。**禁止**在同一批工具调用里 test + commit + push——red 会来不及拦住提交。
3. **gofmt 不查编译**：`gofmt -l` 干净 ≠ 能编译。CI 门禁含 golangci-lint，本地须 0 issues 才 push（新测试常踩 gocritic：`stringXbytes` 改 `bytes.Equal`、手写线性查找改 `slices.Contains`）。
4. **沙箱假性失败**：`go vet/test/build` 在命令沙箱下因 module cache（`~/code/go/pkg/mod`）不可写而报 `operation not permitted`，非代码错误；Go 工具链命令直接禁用沙箱跑。
5. **跨 worktree 落地用 patch/逐段 Edit**，勿整文件 cp 覆盖——worktree 可能基于陈旧 commit，会静默回退他人近期工作。

## 安装方式
```bash
npm install -g @qfeius/makecli
# 或
brew tap qfeius/makecli
brew trust qfeius/makecli
brew install makecli
```

## 文档入口与变更

- Agent 配置 Wave 0 / 1A / 1B / 飞书群聊与保险箱的当前用法见 `internal/skillcontent/agent-management.md`。内置 `skills read makecli` 提供导航，平台子模块保持钉住。下方日期条目为历史记录。


- `diff -f` 和 `apply -f` 支持 Beta 的 `Make.AgentSkill`、`Make.Agent`。Skill 先预检，按作用域锁追踪版本。Agent 只管理显式字段和绑定，删除须声明 `state: absent`。两条命令支持 `--lock-file`，`apply --dry-run` 只接受上述两类清单。新建 Agent 及尚无远端键的技能绑定仅生成本地计划。

- `event` 提供事件目录、事件组管理、通知查询与人工重试。`--app` 指定主应用，所有事件命令默认操作 Beta 环境，生产环境显式传 `--appRole prod`。沿用全局凭证、后端和标准输出。

- 2026-11-05：涉及应用的请求携带 `X-Make-App-Key: <appKey>`；资源方法从显式参数取值，构建/日志与 Agent 列表由编排层传递作用域，无应用身份时省略。

- 2026-11-05：所有面向 Make 服务的 HTTP 请求（API、OCR、Agent、daemon、OAuth）统一携带 `X-Make-Source: cli`，供服务端区分来源。

- `app variable add <KEY> <VALUE>`：优先使用 --app，缺省从 apps/dsl/app.yaml 读取应用，scope 固定 runtime，--appRole 默认 beta、显式 prod 原样传给 API appRole=prod；通过 /secret/v1/variable 查询后创建或更新普通变量，拒绝覆盖密钥，仅保存配置，下次部署时生效。
- `app variable put <KEY> <VALUE>`：沿用 add 的参数、校验和回执，只更新已存在的普通变量并保留说明；不存在或读取失败时不创建，下次部署生效。
- `app variable list/delete`：沿用 runtime 与 --appRole beta|prod（默认 beta）；list 同时列出普通变量和密钥元数据，支持分页及 auto/table/json；delete 仅删除普通变量，输入 key 确认或 --yes，删除在下次部署生效。
- `app secret add/put/list/delete`：固定 runtime、--appRole 默认 beta；add 新增或更新，put 仅更新已有密钥，值经掩码或 --from-stdin 输入；list 仅分页列出密钥元数据，delete 仅删除密钥、输入 key 确认或 --yes；配置变更下次部署生效。
- `apply -f app.yaml`：App 已存在时调用 UpdateResource；properties.vars 按 Beta/runtime 新增或更新，清单删除条目不删除远端变量；properties.requiredSecrets 校验为名称列表后随 App 保存，服务端同步配对应用契约，apply 不创建密钥或检查其值。

- `logs deploy`：默认 app.yaml + HEAD 定位任务；--appRole beta（默认）/prod 选择应用角色，build 查询直接传 beta/prod 并支持配对应用定位；stage=build（默认）/deploy/all，构建读 TOS、部署读 deployment/events；tail 默认每阶段 200 行，独立游标续读；follow 默认总计 3m，超时 124、中断 130；不提供任务 ID 参数。

`app +favo` 是当前用户收藏列表的只读快捷命令，等价于 `app list --filter "workbenchGroup=favorite"`；共享列表执行路径、分页与输出，不增加 API 客户端职责。

```text
AGENTS.md → CLAUDE.md（全局地图）
cmd/AGENTS.md → cmd/CLAUDE.md（命令成员与职责）
```

- 2026-10-09：preflight 增加 D2，验证 `.dockerignore` 规则并检查组件镜像的已知关键输入是否被排除；属于静态预检，不保证完整产物依赖，实现和测试见 `cmd/`。

- 2026-09-22：app pull 重命名为 app clone；文档入口以符号链接共用已有地图。

- 2026-09-22：profile 可配置 context，统一解析优先级为 --context > MAKE_CLI_CONTEXT > profile.context > [settings].context > production；context use 只修改全局默认。

- 2026-10-12：新增 makecli agent create；仅远端创建，应用归属由 --app 指定实际环境 appKey，运行服务固定 make-runtime-service，不调整本地聊天入口。

- 2026-10-13：Agent Meta API 应用归属改为 appKey；agent create 要求 --app，运行服务仍固定。

- 2026-10-13：公开 agent 顶级命令，根命令 --help 展示 Manage agents；保留远端创建与本地运行入口。

- 2026-10-13：新增 app +favo 收藏列表快捷命令，app list 的 --filter 支持 workbenchGroup 等值筛选。


- 2026-10-13：新增 agent list --app <appKey>，分页查询 Agent 概要，auto/table/json 输出与 app list 一致。

- 2026-10-13：agent create 的固定 runtimeKey 更新为 make-runtime-service，帮助、测试与说明同步。

- 2026-10-14：新增 agent delete <agentKey> --app <appKey>，调用 Agent Meta DeleteResource 软删除并保留历史。

- 2026-10-14：app delete 与 agent delete 共用 cmd/delete_confirm.go，统一 key 确认、取消与非交互门禁。

- 2026-10-14：新增 agent info <agentKey> --app <appKey>，支持 --app 位于 info 前，GetResource 查询完整配置。

- 2026-10-14：新增 agent enable/disable <agentKey> --app <appKey>，只更新 status，其他配置保持。

- 2026-10-14：本地聊天与编程入口下沉 agent run，运行参数仅属于 run，agent 命令组默认显示帮助。

- 2026-10-14：新增 agent runtime list，查询运行服务目录并展示在线状态，不要求 --app。

- 2026-10-14：新增 agent model list，查询模型目录，表格展示服务商与多模态能力，JSON 保留可选推理参数，不要求 --app。

- 2026-10-14：新增 agent plugin list，插件摘要表格与含完整 configSchema 的 JSON，不要求 --app。

- 2026-10-14：agent 帮助按 AGENT MANAGEMENT COMMANDS / CATALOG COMMANDS 分类，模板支持分组与未分组命令。

- 2026-10-20：Skill 发布采用 main/beta 分支，安装与清单跟随现有 settings.channel；内嵌 skills read 仍绑定构建快照。

- 2026-10-20：app secret add 提供密码掩码交互与 --from-stdin，复用 SecretService 配置协议；variable/secret 写入使用 --appRole beta|prod（默认 beta，角色原样传给 API），scope 固定 runtime，密钥 debug 正文隐藏。
