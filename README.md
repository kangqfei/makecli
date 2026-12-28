## 说明
makecli 是 make 平台管理的命令行工具

## 安装
npm（macOS / Linux / Windows，x64 与 arm64；安装时不下载，二进制随平台子包一起装入）：
```bash
npm install -g @qfeius/makecli
```
Homebrew：
```bash
brew tap qfeius/makecli
brew install makecli
```
## 强制升级到最新版本
```
makecli update
```
默认会先更新 makecli 二进制，再按 `[settings] channel` 每次同步 Make platform skills；stable 的底层命令为：
```bash
npx -y skills add https://github.com/qfeius/make-platform-skills/tree/main --all -y --global
```
如需只更新二进制，可跳过 skills：
```
makecli update --skip-skills
```
或者使用下面命令
```
git -C $(brew --repo qfeius/makecli) pull && brew upgrade makecli
```
npm 安装的 makecli 执行 `makecli update` 时会自动委托给 `npm install -g @qfeius/makecli@<版本>`（pnpm 安装则委托 `pnpm add -g`），不会绕过包管理器原地替换二进制。

同一用户一次只能运行一个更新任务。`makecli update`、`doctor --fix` 的更新步骤以及 `skills install/update/uninstall` 共用一把锁。遇到冲突时，后来的命令以退出码 1 提示稍后重试。进程结束后系统自动释放锁，无需删除 `~/.make/update.lock`。期间仍可运行 `makecli update --check`。

## 自动更新提示

`makecli app list` 等命令发现新版本时，终端会在结果末尾显示当前版本、可用版本和升级命令。通过管道或 Agent 调用时，JSON 对象中的 `_notice.update` 包含同样的信息。Agent 可读取 `_notice.update.message` 向用户转述提示。

默认每 24 小时检查一次。首次运行、缓存过期或切换通道时，版本检查与命令并行，输出前最多等 1 秒。运行 `makecli update --check` 可立即检查并刷新缓存。用 `makecli settings set check-for-updates false` 关闭自动提示。

## 发布通道（stable / beta）

makecli 二进制与已安装的 Make platform skills 共用两个发布通道：

- **stable**（默认）：CLI 正式版本，Homebrew 与 `makecli update` 默认追踪；Skill 使用 `main` 分支
- **beta**：CLI 额外跟踪 `vX.Y.Z-beta.N` 预发布版本，不进 Homebrew，通过 `makecli update` 或 `npm install -g @qfeius/makecli@beta` 分发；Skill 使用 `beta` 分支

```bash
# 切入 beta 通道：之后裸 update 与后台更新提示自动追踪 beta
# （若出现更高的稳定版会自动收敛回稳定版）
makecli settings set channel beta
makecli update

# 查看当前通道
makecli settings get channel

# 切回稳定通道；稳定版低于手上的 beta 时降级需 --force，或等更高稳定版自然收敛
makecli settings set channel stable
makecli update v0.5.5 --force

# 不切通道，临时安装某个 beta 版本
makecli update v0.6.0-beta.1
```

只切换和更新 Skill，无需替换 CLI 二进制：

```bash
makecli settings set channel beta
makecli skills update

makecli settings set channel stable
makecli skills update
```

`settings set` 只保存通道；`skills install`、`skills update` 和 CLI 更新后的自动同步才覆盖已有同名 Skill，角色设置仍决定同步范围。`skills list` 按同一分支检查更新，顶部展示目标通道和分支；每行 `CHANNEL` 列展示该 Skill 实际安装时记录的通道。JSON 顶层 `channel`、`branch` 是当前目标，`data[].channel`、`data[].ref` 是安装来源。

安装记录中的 `ref=main` 显示 `stable`，`ref=beta` 显示 `beta`；旧记录没有 ref 或使用其他分支/tag 时显示 `unknown`，未安装条目显示 `-`。切换配置不会改变已安装来源；使用会记录 ref 的 `skills` 安装器重新执行 `makecli skills update` 后，列表才能据此显示通道。

切回 stable 也会覆盖安装，不按 Skill 版本号阻止切换；目标分支缺失的已装 Skill 保留，可显式 `skills uninstall`，第三方 Skill 不受影响。

显式安装某个 CLI 版本不修改通道配置，其后的 Skill 同步仍读取 `[settings] channel`。`skills read` 是二进制内嵌的构建快照，使用切换后的全局 Skill 时应让 Agent 读取已安装文件。

`makecli version list` 的 TYPE 列会标注 `Pre-release`，便于分辨预发布版本。

## 功能

### 配置凭证
```bash
# 配置默认 profile 的 access token
makecli configure

# 等同于
makecli configure token

# 配置指定 profile
makecli configure token --profile todo
```

交互示例：
```
Configuring profile [default]
MakeCLI Access Token [****YDUW]:
Credentials saved to ~/.make/credentials
```

凭证保存在 `~/.make/credentials`，格式：
```ini
[default]
access_token = AKIAUXFQEUPWGEXEYDUW

[todo]
access_token = AKIAUXFQEUPWGEXEYDUW
```

### 配置请求参数
```bash
# 交互式配置 X-Tenant-ID 和 X-Operator-ID
makecli configure config

# 配置指定 profile
makecli configure config --profile todo

# 单条设置
makecli configure set X-Tenant-ID tenant_abc
makecli configure set X-Operator-ID op_123

# 单条读取
makecli configure get X-Tenant-ID
```

配置保存在 `~/.make/config`，格式：
```ini
[default]
X-Tenant-ID = tenant_abc
X-Operator-ID = op_123
```

- `X-Tenant-ID` 和 `X-Operator-ID` 会自动作为 HTTP Header 附加到所有 API 请求中

### Access Token 优先级

token 按以下顺序取值，命中即止：

1. `--access-token` / `-t` 命令行参数
2. `MAKE_ACCESS_TOKEN` 环境变量
3. `~/.make/credentials` 中当前 profile 的 `access_token`

服务器地址同构：`--meta-server-url` > `MAKE_META_SERVER_URL` > `~/.make/config` 的 `meta-server-url`，都没配则用当前 context 的内置地址；代码仓库服务无 flag 级，`MAKE_REPO_SERVER_URL` > `repo-server-url` > 内置地址。

后端 context（连哪套 Make 后端：dev / test / production）支持在 profile 中配置默认值：`--context` > `MAKE_CLI_CONTEXT` > 当前 profile 的 `context` > `~/.make/config` 的 `[settings] context` > `production`。`makecli context list` 列出内置 context 并标当前，`makecli context use <name>` 修改全局默认，`makecli context show` 回显本次生效值。`app deploy` 只推 beta，`app promote` 把 beta 发布到 production；`app delete --appRole` 选择删除 beta、prod 或依次删除两者，并等待最终结果。旧版 `[settings] environment` 键不再识别：`makecli doctor` 只检查并标出可修项，`makecli doctor --fix` 原地迁移。

```bash
# CI / 脚本：用环境变量，不落盘、不进 shell history
export MAKE_ACCESS_TOKEN=xxx
makecli app list

# 临时指定一次
makecli -t xxx app list
```

覆盖只替换 token 本身，`X-Tenant-ID`、`X-Operator-ID` 与服务器地址仍取自 `--profile` 对应的配置。`makecli configure verify --output json` 的 `source` 字段（`flag` / `env` / `credentials`）可查看当前生效的 token 来源。

### 全局参数

所有 API 命令均支持以下全局参数：

```bash
# 指定 Meta Server 主机地址（覆盖 $MAKE_META_SERVER_URL 与 config 中的 meta-server-url，/api/make 自动补齐）
makecli app list --meta-server-url https://make.qfei.cn

# 指定 profile
makecli app list --profile todo

# 指定 access token（覆盖环境变量与 credentials 文件）
makecli app list --access-token xxx
```

### 查看版本
```bash
makecli version
```

### 本地运行 Agent

```bash
makecli agent run
makecli agent run -p "Review this project"
makecli agent run --chat-only -p "Hello"
makecli agent run --approve -p "Implement this change"
```

`agent` 无子命令时显示帮助；`run` 为隐藏子命令，默认帮助不显示，可显式调用或查看 `agent run --help`。本地运行参数 `--token`、`--gateway-server-url`、`--model`、`--prompt/-p`、`--system`、`--approve`、`--chat-only` 仅属于 `run`；token 默认读取 `MAKE_AGENT_TOKEN`，gateway 默认使用 `MAKE_AGENT_SERVER_URL` 或当前 context。默认使用编程工具，`--chat-only` 使用纯聊天；不传 `-p` 进入交互模式。

### 管理应用中的 Agent

工程根目录默认读取 `apps/dsl/app.yaml`，通过 Meta 查询配对的 Beta，缺少配对即停止。指定 `--appRole prod` 选择生产。工程外传 `--app <actualAppKey>`，直接使用该应用，不做环境转换。仅传 `--app` 不额外查询 Meta，同时传角色会校验一致性。模型和运行服务目录无需指定应用。

```bash
makecli agent plugin list --app expense_app --type skill --owner-scope app --expand usage,files
makecli agent plugin info demo --version 1 --expand files
makecli agent plugin file demo SKILL.md --out entry.md
makecli agent plugin usage demo
makecli agent doctor expense_agent
makecli agent export expense_agent --output yaml
makecli agent update expense_agent --prompt-file prompt.txt --expected-version-id "$REV" --dry-run
makecli agent binding list expense_agent
makecli agent binding update expense_agent --binding "$ID" --enabled=false --dry-run
makecli agent channel status expense_agent --channel webchat
makecli agent skill init ./demo
makecli agent skill validate ./demo
makecli agent skill push ./demo --dry-run
```

更新只提交指定字段。清空使用 `--clear-description` 或 `--clear-prompt`。单独指定 `--model` 时只更新模型绑定。`--plugins-json` 会整体替换绑定。版本冲突时先回读并比较，不能自动重放。只读体检不触发渠道核验。导出默认 YAML，也可指定 `--output json`。如需直接比对或预演，运行 `makecli agent export expense_agent --manifest > agent.yaml`，核对清单中的 `appKey`、`key` 和渠道开关，再分别执行 `makecli diff -f agent.yaml` 和 `makecli apply -f agent.yaml --dry-run`。

应用级 `agent skill` 支持公开 GitHub 链接、本地目录和单文件发布，与本机 `skills` 安装分开。发布前核对能力回显、候选、文件增删和安全告警。凭据不要写进参数或 YAML，远端输出仅作为数据处理。完整示例见[内嵌操作指南](internal/skillcontent/agent-management.md)，也可运行 `makecli skills read makecli references/agent-management.md`。

### 从公开 GitHub 导入 Skill

本机可以匿名读取 GitHub 时，先校验源包并取得固定提交链接。`validate` 无需 Make 登录，不接受 `--app`。支持常规直连、Clash 等 TUN 客户端的 `198.18.0.0/15` 虚拟 DNS 地址和可信的 `HTTPS_PROXY`。本机无法连接 GitHub 时，可以直接用原链接运行 `push --dry-run`，由 Make 服务端拉取和扫描。

```sh
URL='https://github.com/anthropics/skills/tree/main/skills/brand-guidelines'
makecli agent skill validate "$URL"
# 将上一条 JSON 的 pinnedUrl 赋给 PINNED_URL，APP 使用实际 Beta 应用键
makecli agent skill push "$PINNED_URL" --app "$APP" --appRole beta --dry-run --output json
# 确认 status 为 ready，审阅附件变化和 warnings，将 candidate.package.manifestDigest 赋给 DIGEST
# 仅在已授权发布时执行
makecli agent skill push "$PINNED_URL" --app "$APP" --appRole beta --expected-manifest-digest "$DIGEST" --yes --output json
# 发布结果不明时，先用正式请求 ID 查询
makecli agent skill status "$REQUEST_ID" --app "$APP" --appRole beta
```

**GitHub 的 tree、blob 和 raw SKILL.md 链接都会导入整个技能目录。** 更新会替换整包，旧包独有的附件将被删除。明确更新时，预览和发布都要加 `--key "$KEY" --expected-version "$VERSION"`，检查 `addedFiles`、`modifiedFiles`、`removedFiles` 和安全警告。遇到冲突或摘要变化先停下，重新核对目标和内容。

`owner/repo` 默认是本地路径。指定公开仓库可写 `gh:owner/repo`、`gh:owner/repo/子目录` 或 `--source github owner/repo`。仓库包含多个技能时，从 `github_skill_subdir_required` 的 `candidates` 中选一个 `pinnedUrl` 重新校验。不要传带凭据或查询参数的链接。`--source local` 可明确选择同名本地目录。

### 用清单管理 Agent 和 Skill

`Make.AgentSkill` 的 `properties` 中只填 `path`、`url` 之一。可将校验得到的 `pinnedUrl` 写入 `url` 固定提交。使用分支链接时，每次比较都会重新读取上游。先运行 `makecli diff -f skill.yaml --output json`，核对 `agentSkills[].candidateDigest` 和文件变化，再将摘要写入 `properties.expectedManifestDigest`。`apply -f skill.yaml --dry-run` 不写锁。摘要变化会停止该项发布，锁文件只跟踪应用映射和已发布版本，不能固定分支。

```yaml
type: Make.AgentSkill
key: brand_guide
name: 品牌指南
appKey: shop
properties:
  url: https://github.com/anthropics/skills/tree/main/skills/brand-guidelines
  # expectedManifestDigest: "审阅后的 64 位小写十六进制摘要"
```

```bash
makecli diff -f agents.yaml --output json
makecli apply -f agents.yaml --dry-run
makecli apply -f agents.yaml
```

`Make.Agent` 与 `Make.AgentSkill` 固定操作 Beta。只更新声明的字段和绑定，删除绑定须显式写 `state: absent`。Skill 用 `.make/agent-skills.lock.json` 记录应用范围内的键、版本和摘要，两条命令都支持 `--lock-file`。

预检时文件中只能包含这两类资源。已有 Agent 的变更和 Skill 包使用服务端预检。新建 Agent 或绑定尚未发布的新 Skill 时，CLI 会明确标出仅在本地生成的计划。见 [YAML 示例和操作边界](internal/skillcontent/agent-management.md#用-yaml-管理-beta)。

### 查看 Agent 模型目录

```bash
makecli agent model list
makecli agent model list --page 2 --size 20 --output json
```

不要求 `--app`，沿用全局凭证与 context。分页默认 1/20，size 上限 100；表格显示 KEY / NAME / PROVIDER / MODEL / MULTIMODAL，JSON 保留完整模型字段与分页；模型 key 用于 `agent create --model`。

### 查看 Agent 运行服务目录

```bash
makecli agent runtime list
makecli agent runtime list --page 2 --size 20 --output json
```

不要求 `--app`，沿用全局凭证与 context。`--page` 默认 1、`--size` 默认 20（1–100）；auto 在终端显示 KEY / NAME / SCOPE / ONLINE 表格，在管道中输出完整目录字段与分页 JSON。ONLINE 表示当前在线状态。

### 创建 Agent

```bash
makecli agent create expense_agent --app expense_app --model deepseek --name "报销助手"
makecli agent create expense_agent --app expense_app --model deepseek \
  --prompt-file prompt.txt --plugins-json @plugins.json --output json
```

只创建远端配置。省略 `--runtime` 时由服务端选择默认运行服务。模型通过 `make_model` 绑定传递，和插件数组内的同名绑定冲突时会报错。
`--model` 必填；`--name` 默认等于 agentKey；`--status` 默认 `disabled`，可显式传 `enabled`。
`--prompt` 与 `--prompt-file` 互斥；`--plugins-json` 接受内联 JSON 数组、`@文件` 或 `-`（标准输入），插件项格式为 `{"pluginKey":"mcp_make","enabled":true,"config":{}}`。
凭证建议使用已登录的 profile，后端沿用全局 context；输出默认 auto，终端显示创建结果，管道或 Agent 调用时输出保存后的 Agent JSON。

### 列出 Agent

```bash
makecli agent list --app expense_app
makecli agent list --app expense_app --output table
makecli agent list --app expense_app --page 2 --size 20 --output json
```

`--page` 默认 1，`--size` 默认 20，范围 1–100。
输出沿用 `app list`：auto 在终端显示表格，在管道中输出 JSON；表格列为 KEY / NAME / DESCRIPTION / VERSION / STATUS / CREATED AT，并显示当前条数与总数。
JSON 包含 `data` 概要数组和 `pagination.count/page/size/total`，不展开 `prompt` 或 `plugins`；空列表返回 `data: []`。

### 查看 Agent 详情

```bash
makecli agent info poc_agent --app agent_poc
makecli agent info poc_agent --app agent_poc --output json
```

文本展示版本、模型、提示词、插件配置和渠道状态，JSON 返回完整 Agent 配置。

### 启用或停用 Agent

```bash
makecli agent enable poc_agent --app agent_poc
makecli agent disable poc_agent --app agent_poc
```

仅更新 `status` 为 `enabled` / `disabled`，名称、提示词、模型和插件配置保持不变。Agent 和 WebChat 启停均可用 `--expected-version-id` 校验版本、`--request-id` 指定幂等键、`--dry-run` 预检。Agent 启停支持 `--output auto|table|json`，JSON 返回完整 Agent，预检结果不会保存。

### 删除 Agent

```bash
makecli agent delete invoice_agent --app invoice_app
makecli agent delete invoice_agent --app invoice_app --yes --output json
```

可传 `--expected-version-id` 校验配置版本。软删除 Agent，保留历史记录。与 app delete 一致，默认要求输入 Agent key 确认，--yes/-y 跳过；非交互环境必须加 --yes。输出默认 auto，终端显示删除结果，管道输出 `key`、`appKey` 和 `deleted: true`。

### 列出 App

```bash
# 终端里默认表格输出；被管道 / 脚本 / AI Agent 调用时自动切为 JSON
makecli app list

# 显式指定输出格式（不受终端环境影响）
makecli app list --output json
makecli app list --output table

# 分页查看第 2 页，每页 10 条
makecli app list --page 2 --size 10

# 列出当前用户收藏的 App
makecli app +favo

# 与快捷命令等价的显式筛选
makecli app list --filter "workbenchGroup=favorite"

# 收藏列表沿用分页和输出格式
makecli app +favo --page 2 --size 10 --output json

# 列出当前用户创建的 App
makecli app +mine

# 与 +mine 等价的显式筛选
makecli app list --filter "workbenchGroup=created"

# 我的应用沿用分页和输出格式
makecli app +mine --page 2 --size 10 --output json
```

`app list` 支持的输出格式：

- `--output auto`（默认）stdout 是终端则表格，否则（管道、CI、AI Agent 调用）JSON
- `--output table` 强制表格输出
- `--output json` 输出 `data` 和 `pagination`，便于脚本或 AI Agent 消费
- 列表模式支持 `--page` 和 `--size`，其中 `--page` 默认从 `1` 开始

`app +favo` 是只读查询快捷命令，复用 `app list` 的过滤、分页和输出；收藏范围固定，不接受 `--filter` 覆盖。

`app +mine` 列出当前用户创建的应用，固定使用 `workbenchGroup=created`；分页和输出与 `app list` 一致，不接受 `--filter` 覆盖。

### 列出 Entity
```bash
# 列出指定 app 下的全部 entity（终端默认表格，管道/Agent 下默认 JSON）
makecli entity --app TODO list

# 以 JSON 输出 entity 列表
makecli entity --app TODO list --output json

# 分页查看第 2 页，每页 10 条
makecli entity --app TODO list --page 2 --size 10

# 查看单个 entity 详情
makecli entity --app TODO list Task

# 以 JSON 输出单个 entity 详情
makecli entity --app TODO list Task --output json
```

`entity list` 支持的输出格式：

- `--output auto`（默认）终端为表格/详情文本，管道/Agent 下为 JSON
- `--output table` 强制表格/详情文本输出
- `--output json` 列表模式输出 `data` 和 `pagination`，详情模式输出单个 `data` 对象
- 列表模式支持 `--page` 和 `--size`，其中 `--page` 默认从 `1` 开始

### 批量导入 Record

```bash
makecli record import --app crm --entity order --json orders.json
makecli record import --app crm --entity order --data-json '[{"order_no":"A-001"},{"order_no":"A-002"}]'
```

`--json` 接收文件路径，`--data-json` 接收内联 JSON 数组，两个参数必须二选一。数组包含 1–100 个记录对象，同批记录属于同一实体，调用方需要该实体的 `data.record.bulkCreate` 权限。

命令输出总数、已创建数和失败数，并按输入数组中的对象序号列出失败原因。全部创建成功退出 `0`，有任一失败或请求出错时退出 `1`。部分成功时，可以修正失败项后只提交这些记录。超时或回执不完整时，先核对已经创建的记录再决定重新提交哪些项。

---

### 事件与回调

事件订阅把选定对象的新增、修改或删除事件，以 Make 的标准格式发送到指定 HTTPS 地址，由接收方处理。例如，每新增一条巡店记录，门店系统就收到一条回调；是否提醒店长，由门店系统判断。如果希望 Make 判断巡店结果，只在不合格时发送飞书消息，应配置自动化规则。

每条事件命令用 `--app` 指定主应用的 key。默认操作 Beta 环境；要操作生产环境，请在同一组命令中都加 `--appRole prod`。Beta 环境也会向配置的地址发送真实回调。

#### 查看可订阅的事件

```bash
makecli event catalog list --app visit_app
```

事件目录按对象列出可订阅的事件，需要事件组管理权限。订阅配置的 `eventTypes` 使用以下事件标识。

| 事件标识 | 触发时机 |
| --- | --- |
| `make.record.created` | 新增一条记录 |
| `make.record.updated` | 修改记录的字段或状态，恢复已删除记录也归在此类 |
| `make.record.deleted` | 在 Make 中删除一条记录，触发条件是记录进入已删除状态（软删除） |

#### 管理事件组

```bash
makecli event subscription list --app visit_app
makecli event subscription get <subscription-id> --app visit_app
```

创建事件组前，准备能通过 Make 地址验证的接收端，并确认拥有事件组管理权限和当前应用的密钥写入权限（`secret.variable.write`）。以下 `subscription.json` 订阅「巡店记录」新增事件。

```json
{
  "name": "巡店记录同步",
  "callback": {"url": "https://receiver.example/events"},
  "eventSubscriptions": [
    {"entityKey": "visit", "eventTypes": ["make.record.created"]}
  ]
}
```

```bash
makecli event subscription create --app visit_app --json subscription.json
makecli event subscription update <subscription-id> --app visit_app \
  --expected-version 1 --json changes.json
makecli event subscription delete <subscription-id> --app visit_app \
  --expected-version 2
```

`--json` 接收文件路径，`--data-json` 接收一个内联 JSON 对象，两者不能同时使用。创建时必须二选一；修改只传需要变更的字段，仅轮换凭据时可省略两个参数。例如，已生成完整订阅配置时可用内联方式创建，改名时只提交 `name`：

```bash
# 与上面的文件创建方式二选一
makecli event subscription create --app visit_app --data-json "$SUBSCRIPTION_JSON"

# 订阅 ID 和版本号取自事件组详情
makecli event subscription update "$SUBSCRIPTION_ID" --app visit_app \
  --expected-version "$CONFIG_VERSION" --data-json '{"name":"巡店记录同步（更新）"}'
```

创建时按提示输入 Verification Token，启用加密时用 `--encrypt` 同时输入 Encrypt Key。无交互终端时可用 `--from-stdin` 单独读取凭据 JSON，不要把凭据放进配置或命令行参数。修改和删除使用详情返回的 `configVersion`；删除时按提示输入事件组 ID 确认。

如果创建或修改超时、断线且结果不明，请在同一 Make 后端、同一应用环境下，用原参数、配置和凭据重试。用 `--client-request-id` 传入原请求 ID，自动生成的 ID 会在命令输出中显示。修改时也要复用原 `--expected-version`。

修改订阅范围时，`eventSubscriptions` 会整体替换当前订阅清单，请填写要保留和新增的全部对象及事件。移除整个对象时，用 `--confirm-removed` 指定该对象的 key，多个 key 用逗号分隔。

#### 查看投递记录

```bash
makecli event notification list --app visit_app
makecli event notification get <notification-id> --app visit_app
```

查询事件组和通知需要查看事件与回调权限。通知详情包含投递状态和发送尝试，具有正文查看权限时可用 `--include-payload` 查看请求正文及可用的响应预览。筛选、分页、脚本输出及人工重试的参数可在相应命令的 `--help` 中查看。

- 配置事件组、准备接收地址并确认收到第一条通知。[Make 平台操作手册 | 事件与回调](https://zhishuqifei.feishu.cn/docx/QCXpdmXINoQXYgx33TbczdmTn8g)
- 实现接收地址验证、解析事件消息、验签和解密。[事件与回调接收端开发指南](https://zhishuqifei.feishu.cn/docx/UAWzdsBsToLdyux4DZOcAocgneh)

---

### 应用变量与密钥

默认从项目的 `apps/dsl/app.yaml` 读取应用身份；指定 `--app <appKey>` 时直接使用该 key，可在项目外执行。变量与密钥的 add/put/list/delete 均支持：

```bash
makecli app variable add BASE_URL https://api.example.com
makecli app variable put BASE_URL https://api-v2.example.com
makecli app variable put LOG_LEVEL debug --appRole prod --output json
makecli app variable list
makecli app variable list --app todo_minimal
makecli app variable list --appRole prod --page 1 --size 100 --output json
makecli app variable delete BASE_URL
makecli app variable delete BASE_URL --appRole prod --yes
makecli app secret add OPENAI_API_KEY
# Enter a secret value: ************
makecli app secret put OPENAI_API_KEY
makecli app secret list --output json
makecli app secret delete OPENAI_API_KEY
makecli app secret delete OPENAI_API_KEY --appRole prod --yes

makecli app secret add OPENAI_API_KEY --appRole prod
printf '%s' "$OPENAI_API_KEY" | makecli app secret add OPENAI_API_KEY --from-stdin
```

固定写入 runtime，`--appRole beta|prod` 默认 `beta`，角色原样传给 API；后端 context 仍使用 `--context production`。同名同类型配置更新，拒绝跨类型覆盖。保存后需要应用配置才能生效。密钥输入显示掩码，交互提示写入 stderr，支持 `--output auto|table|json`；debug 隐藏密钥写入的请求及响应正文，列表请求正常展示筛选与分页，响应仅移除密钥值。`--from-stdin` 允许空值、保留空格和内部换行，仅去除一个末尾 LF 或 CRLF，值最多 32 KiB。

`variable put <KEY> <VALUE>` 只更新已存在的普通变量，保留原有说明，支持空字符串；变量不存在、读取失败或类型为密钥时返回错误，不创建变量。更新后需应用配置。

`secret put <KEY>` 只更新已存在的密钥，保留说明；输入方式与 `secret add` 一致，支持掩码输入和 `--from-stdin`，不接受值参数。`secret list` 仅列出密钥元数据，支持 `--page`、`--size` 和 `--output`，表格值显示 `(encrypted)`、JSON 省略 value。`secret delete` 只删除密钥，输入 key 确认或使用 `--yes/-y`；非交互环境必须显式使用 `--yes`。更新与删除均需应用配置才能生效，不改写 app.yaml 的 requiredSecrets 声明。

`variable list` 固定查询 runtime，列出普通变量及密钥元数据，密钥值显示 `(encrypted)`；`--page` 默认 1，`--size` 默认 20（1–100），JSON 包含 `data` 与 `pagination`。`variable delete` 仅删除普通变量，默认输入 key 确认，`--yes/-y` 跳过；非交互环境必须显式使用 `--yes`。删除不会触发部署或改写 app.yaml；若变量仍在 `properties.vars` 中，后续 apply 会重新创建它。

#### 将配置应用到 Beta

在应用项目中执行 `makecli app deploy` 会应用 Beta 环境当前保存的全部运行时变量和密钥，包括其他人保存的更改和删除。只改配置时可以直接部署同一提交。生产环境配置不受影响。部署账号需要有读取 Beta 配置列表和应用配置的权限。

```bash
makecli app variable add LOG_LEVEL debug
makecli app deploy --wait --timeout 8m
```

- 普通部署推送完成并启动本机后台任务后立即返回，输出临时日志路径。后台任务最多用 5 分钟等待对应构建和 Beta 就绪并提交配置，提交后退出。前台成功仅表示推送和任务启动成功。
- `--wait` 在前台等待配置生效，确认运行版本与提交配置前读取的保存版本一致。构建、Beta 就绪和配置共用 `--timeout`，默认 5 分钟。CI 或短生命周期容器建议使用此模式，以免本机退出时终止后台任务。
- `--status` 和 `--status --wait` 只查询代码部署，不提交配置。若超时或提交失败，可在相同项目和后端重新执行 `app deploy --wait`。已生效且未变化的配置由部署服务幂等处理。

---

### 重新构建

`makecli app redeploy` 对应控制台的「重新构建」。它直接使用目标环境最近一次构建的代码，即使上次构建失败。该提交可能与当前线上版本不同。命令不推送本地代码，也不会额外调用 Beta 配置应用接口。

```bash
makecli app redeploy                                     # 当前项目的 Beta
makecli app redeploy --app myapp --wait                   # 指定应用，等待 Beta 就绪
makecli app redeploy --app myapp --appRole prod --wait    # 立即重建 Prod，无确认提示
makecli app redeploy --status --output json               # 只读查询当前项目 Beta 最新任务
makecli app redeploy --status --wait --timeout 10m        # 等待查询时选中的任务
```

`--app` 优先，未指定时读取 `apps/dsl/app.yaml`。应用角色默认 `beta`，显式传 `--appRole prod` 才操作 Prod。无需本地 Git 仓库。每次发起都会创建新任务。

- 不带 `--wait` 时，成功表示拿到创建回执或状态快照。JSON 的 `status` 是构建状态。
- `--wait` 默认等待 5 分钟，构建成功且同一任务、同一提交的部署为 Ready 时退出 0。构建失败、取消或部署失败退出 2。其他错误退出 1。
- 超时退出 124，已取得的任务回执会保留。用相同应用、角色、后端和凭证执行 `--status`，核对 `buildTaskId`。其他人可能已经发起更新的构建。

---

### 自动化

自动化规则让应用在指定时间或数据发生变更时，按设定的条件执行动作，例如发送 HTTP 请求或飞书消息。

#### 创建自动化规则

以“大额采购订单提醒”为例：每当新建采购订单，如果金额超过 10 万元，Make 就把订单号发送到采购系统的提醒接口。按[规则示例](docs/automation.md)准备好 `purchase-alert.yaml` 后，先校验，再创建：

```bash
# 只校验，不保存
makecli automation validate -f purchase-alert.yaml --app purchasing

# 创建规则，暂不启用
makecli automation create -f purchase-alert.yaml --app purchasing
```

`validate`、`create`、`update` 都接受两种输入，必须二选一：`-f` 读取 JSON 或 YAML 文件；脚本已生成完整规则 JSON 时，可直接使用 `--data-json "$RULE_JSON"`，不必写临时文件。例如：

```bash
makecli automation validate --data-json "$RULE_JSON" --app purchasing
```

内联输入只接受一个完整规则对象，不接受数组或局部修改。不要把明文凭据放进命令参数；敏感认证头使用 Secret 引用。在应用项目内可省略 `--app`。默认操作 Beta 环境；要操作生产环境，请在同一组命令中都加 `--appRole prod`。校验不通过时返回具体字段和原因，退出码非零。
Beta 环境不是模拟执行，启用后仍可能发送真实的 HTTP 请求或飞书消息。
用 `makecli automation --help` 查看命令目录，或用 `makecli automation update --help` 查看单个命令的参数和示例。

#### 查看和修改自动化规则

```bash
# 按名称查找采购规则
makecli automation list --keyword 采购 --app purchasing

# 导出完整定义，编辑 purchase-alert.json 中要修改的部分
makecli automation get purchase_alert --app purchasing > purchase-alert.json
makecli automation update purchase_alert -f purchase-alert.json --app purchasing
```

`list` 返回规则摘要；修改要用 `get` 返回的完整定义。`update` 替换完整定义，省略 `status` 才会保留当前启停状态。如果规则已启用，先查看命令列出的变更字段路径，确认后在同一条更新命令末尾加 `--confirm`。

#### 启用或停用自动化规则

```bash
# 确认接收地址和发送内容后，开始监听新的采购订单
makecli automation enable purchase_alert --app purchasing --confirm

# 不再触发新执行，保留已有执行记录
makecli automation disable purchase_alert --app purchasing
```

#### 查询自动化执行记录

```bash
makecli automation run list --key purchase_alert --app purchasing

# 查看一次执行的动作结果（将 10001 换成上一步返回的 runId）
makecli automation run get 10001 --app purchasing
```

执行失败时，先核对已完成的动作，再选择[从失败步骤恢复或重新执行](docs/automation.md#恢复失败的执行)。

默认输出 JSON。`recordReady=false` 表示执行记录尚未就绪，可稍后用同一 `runId` 再查；就绪后从 `run.actionResults` 查看各动作的状态和失败原因。

---

### 按 Trace ID 查询运行日志

```bash
makecli logs runtime --trace-id 9615209586ba957b3423f1023fd2d601
```

命令无需应用标识和时间范围，按时间正序读取运行日志并自动翻页。`--output auto|table|json` 控制输出；JSON 包含 `data`、`total` 和 `truncated`，结果未取全时 `truncated` 为 true。该能力依赖 Console 日志接口支持不传应用及时间的 Trace ID 查询；旧接口会返回错误。

### 构建与部署日志

```bash
makecli app deploy
makecli logs deploy

# 部署阶段：实例创建或更新、启动、健康检查
makecli logs deploy --stage deploy

# 构建和部署两个阶段，持续跟随
makecli logs deploy --stage all -f

# 查看生产环境同一提交的日志
makecli logs deploy --appRole prod --commit-sha <40位SHA> --stage all

# 最后 100 行并继续跟随；--timeout 仅用于 --follow，默认 3m
makecli logs deploy --tail 100 -f --timeout 2m

# 在项目外指定应用和完整提交 SHA
makecli logs deploy --app <appKey> --commit-sha <40位SHA> --output json

# 跳过已有日志，只读取之后新增的内容
makecli logs deploy --tail 0 -f

# 读取全部历史，或使用此前返回的游标续读
makecli logs deploy --tail -1
makecli logs deploy --commit-sha <40位SHA> --cursor <nextCursor>
```

`logs deploy` 默认从 `apps/dsl/app.yaml` 读取应用，从 Git HEAD 读取提交 SHA。`--appRole beta|prod` 默认 `beta`，选择应用角色对应的环境，按 SHA 查询并固定任务；使用配对应用的 key 时会定位所选角色的应用。`--stage build`（默认）查看安装依赖、编译、构建及推送镜像的日志；`--stage deploy` 查看实例创建或更新、启动、健康检查的部署事件；`--stage all` 按构建、部署顺序输出。日志读取完成不代表发布成功。

`--tail N` 限制每个阶段首次读取的历史行数，默认 200；`0` 跳过该阶段已有日志，`-1` 读取全部。构建日志由服务端截取，部署事件由 CLI 分页读取后截取。`all` 分别保留两个阶段的最后 N 行。`--stage all --tail 0 --follow` 先保存构建日志起始游标，再扫描部署历史并保存部署游标；扫描期间新增的构建日志按已保存游标续读。两个日志流各有独立的初始快照，不是同一时刻的原子快照。先输出新增构建日志，构建完成后从已保存的部署游标继续读取，不再次跳过部署内容；部署起点确定后新增的事件，包括最终失败事件，都会按游标读取。显式 `--tail` 与 `--cursor` 互斥；指定游标时不应用默认行数限制。构建日志服务端需支持 `tailLines`，旧服务可使用 `--tail=-1` 读取。

`--cursor` 使用同一阶段上次返回的 `nextCursor`：`build` 为字节偏移，`deploy` 为事件序号，`all` 为包含两个阶段位置的组合游标。组合游标绑定构建任务，不能用于另一任务。构建失败或取消且未进入部署时，部署阶段返回空日志并结束跟随。

`--follow` / `-f` 等待任务创建并持续输出正文，`--timeout` 支持 `3m`、`180s` 等时长，总超时默认 3 分钟，覆盖任务查询、请求、轮询和进程输出。stdout 或 stderr 管道阻塞时仍会退出；stderr 堵塞时，最后的超时或中断提示可能无法输出。超时仅停止本地读取，返回 124；Ctrl+C 返回 130；读取成功返回 0，参数或接口错误返回 1。

单次读取的 `--output auto` 在终端输出正文，在管道或 Agent 下输出 JSON（`appKey`、`appRole`、`commitSha`、`stage`、`content`、`nextCursor`、`completed`）；`appRole` 为本次选择的 `beta` 或 `prod`。`--output table` 可强制正文。跟随模式不支持 JSON，诊断信息写入 stderr。后端与凭证沿用 `--context` / `--profile`。

## 开发指南
### 编译
```
make
```

### 单元测试
```
make test
```

### 安装本地
```
make local
```

为 profile 配置默认后端：`makecli --profile wangLeiTest configure set context test`。读取使用 `configure get context`，清除使用 `configure set context ""`。仅未配置时向下回退，当前优先级的非法值直接报错。
