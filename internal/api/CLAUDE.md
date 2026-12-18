# internal/api/
> L2 | 父级: /CLAUDE.md

- `event.go` 通过 Meta App 配对信息定位所选环境，再以该环境的实际 App key 调用 Change 管理接口。复用应用请求头、追踪及敏感请求脱敏，事件请求拒绝重定向。
- `event_subscription_write.go` 封装 Change 事件组写接口，保留配置版本、幂等 ID、移除确认及凭据错误脱敏。

## 资源标识符语义
- `automation.go` 按 App 调用自动化配置、校验和运行查询接口，保留分页与运行状态。
所有资源（App / Entity / Field / Relation）采用 Key + Name 双轨制：
- **Key**: 英文字母 / 数字 / 下划线，长度 2-20，不可以下划线开头，创建后不可修改，用作唯一标识符
- **Name**: 必填的展示名，允许中英文数字下划线，可修改
- 父级引用通过 AppKey（Entity/Relation → App）、EntityKey（RelationEnd → Entity）、RelationKey/TargetFieldKey 等 *Key 字段实现

## ErrNotFound 哨兵契约
- `ErrNotFound = errors.New("资源不存在")` 是包级导出哨兵，用 `errors.Is(err, api.ErrNotFound)` 判定
- `GetApp / GetEntity / GetRelation / GetBuildTask / GetAgent` 仅在资源"确实不存在"时返回（用 `%w` 包裹）：业务码 404，或 code==200 且主键为零值（服务端软空响应约定）
- 传输错误 / 非 404 的非 200 业务码 / 解码失败 → 原样返回，**绝不**映射为 ErrNotFound
- 设计意图：把"不存在"语义收口到单一哨兵，让 apply 的 create-or-update 决策摆脱 `Key != ""` 启发式，杜绝把瞬时/传输故障误判为"不存在"而误建重复资源或把 update 降级为 create
- `checkGetResult(code, msg, exists)` 是三态收敛 helper（存在/不存在→ErrNotFound/真实错误）；exists 由调用方按资源主键判定（Meta 资源 `data.key != ""`、构建任务 `data.id != 0`），字符串/数字主键统一收敛

## ErrAuthFailed 哨兵契约
- `ErrAuthFailed = errors.New("鉴权失败")` 是包级导出哨兵，用 `errors.Is(err, api.ErrAuthFailed)` 判定
- 后端走 HTTP 200 包 `{code,msg}`，拿不到 401 → 只能靠**业务码**识别：`authFailedCode = 990300403`（已知 token 验证失败码，后端无公开码表，有新鉴权码段在此扩展）
- 识别点：`do()` 用轻量探针读 code（覆盖 Meta/Data/Repo 全部走 do 的方法）；`integration.go` 的 OCR 自发请求，单独以 `result.Code` 判定；`user.go` 的 GetUserInfo 走 GET，用接口自身的直白 401（`notLoggedInCode`）判定（探针也会先命中 990300403）。三处共用 `authFailedErr(code,msg)` 单一构造点（`%w` 包裹哨兵 + 保留原始 code/msg 供上层展示）
- 设计意图：把横切的"鉴权失败"语义收口到单一哨兵，api 层只报事实、不管呈现；cmd 层（errors.go reportExecuteError）用 errors.Is 统一翻译成 `makecli login` 引导。与 ErrNotFound 同为"事实 vs 呈现"的分层边界

## UniqueConstraintError 类型化错误契约
- `UniqueConstraintError{Constraint, Fields, Message}` 是包级导出错误类型，用 `errors.As(err, &api.UniqueConstraintError{})` 判定；表示写入 Record 违反 Entity 唯一性约束
- 后端走 HTTP 200 包 `{code,msg,data}`，唯一冲突业务码 `conflictCode = 409`，`data` 回传冲突的约束 `constraint` 与参与字段 `fields`
- 收口：`conflictData{constraint,fields}` 承载冲突形态，`writeStatusErr(code,msg,data json.RawMessage)` 单一翻译器——409 → 解析 data 得约束名/字段并构造 UniqueConstraintError（解析失败退回 msg 兜底），其余非 200 → 通用「API 错误」；顺带收口原本散落各写方法的非 200 翻译重复
- **data 延迟解析纪律**：写路径的 `data` 一律以 `json.RawMessage` 收着，判完 code 再按分支解析。成功响应的 data 形态由各端点自定（`DeleteApp` 回 `true`，`CreateRecord` 回对象），把 409 专用形态绑到成功路径会让标量 data 直接解码失败
- 识别点：`post()`（覆盖 UpdateRecord/UpdateRecordsBatch 及所有写）+ `CreateRecord`（走 do，成功后再解 recordID）。Error() 串自解释（`唯一性约束冲突 [name]：字段 (...) 已存在相同值`），cmd 层无需特判，照常打印
- 设计意图：与 ErrNotFound / ErrAuthFailed 同为「api 报事实、cmd 管呈现」的分层边界

## 成员清单
- `record.go` 的 `BulkCreateRecords`：通过同一 Record 路由提交一次批量创建并核对回执完整性。按条失败保留在明细中，无法确认结果时返回 `ErrBulkCreateOutcomeUnknown`，导入诊断只记录安全的请求摘要。
- `record_bulk_create_test.go`：覆盖批量请求与数值精度、逐条回执、请求级拒绝、网关错误、超时、重定向和导入诊断脱敏。
- `runtime_log.go`：调用 Console 日志列表的 Trace ID 查询，透传运行日志分页；不添加应用和时间参数。
- `app_header_test.go`: 覆盖 App/Entity/Relation/Record/变量/密钥/Agent/仓库/发布/日志的应用身份头、appRole 原值透传、显式作用域覆盖及复用隔离。
- `app_update_test.go`: UpdateApp 的 Meta 路由、requiredSecrets/空列表透传、业务错误和无效响应测试。
- `variable.go`: Variable / VariableProperties 与 Get/List/Create/Update/DeleteVariable；POST /secret/v1/variable，Get/Delete 显式传普通变量类型，appRole 由客户端注入、服务端解析实际 AppKey，Get/List 保留实际 key 并拒绝空身份/混合应用，scope 显式传递；列表按 API 文档字段 properties.scope 筛选、保留分页与 meta、清除密钥值，debug 保留筛选请求及安全响应；DeleteResource 由服务端事务校验类型，密钥写入隐藏正文并清理错误中的值。
- `secret.go`: GetSecret / ListSecrets / DeleteSecret 显式限定 Make.Secret；列表在服务端按 properties.scope/type 筛选且 debug 仅移除密钥值，删除携带完整命名空间并由事务校验类型；敏感操作克隆 debug sink 隐藏正文，错误明文替换保留哨兵链，不污染共享客户端。
- `secret_test.go`: Secret 类型 CRUD-L、列表服务端 properties.scope/type 筛选与分页、类型不符响应拒绝、text/JSON 写入正文隐藏及列表安全展示、错误反射脱敏、错误链与客户端隔离测试。
- `variable_test.go`: 变量 CRUD-L 请求形态、beta/prod 实际 AppKey 解析与 properties.scope 筛选隔离、分页、空值保留、错误分类、损坏回执拒绝及列表 debug 请求可见/密钥值脱敏测试。
- `build_log.go` / `build_log_test.go`：BuildLogChunk、BuildLogOptions 与 GetBuildLog/GetBuildLogWithOptions，固定 BUILD scope，支持 tailLines 回执校验及游标；GetAppContext 让配对查询共用取消期限。空日志合法、缺 data 拒绝；请求契约、业务错误和取消测试。
- `build.go`：GetBuildTaskContext 用于日志查任务，GetBuildTaskByIDContext 固定 ID 查终态；OrgID 仅供部署事件路由，不改变状态 JSON 输出。旧 GetBuildTask 委托同一路径。
- `deployment_log.go` / `deployment_log_test.go`：GetDeploymentLog 按租户、实际 Beta appKey、任务 ID 和事件序号读取 deployment/events；复用认证/追踪/取消，请求契约、异常回执与超时测试。
- `client.go`：requestContext 使用 NewRequestWithContext；旧 request 以 Background 委托，认证、追踪和解码保持统一。
- `client.go`（App 配对知识）: App.Role（meta.appRole，缺省视为 prod）/ PairAppKey / HostedEnv（beta 角色承载 EnvBeta，prod 承载 EnvProduction）/ KeyForEnv(env)（自身承载则自己，否则配对 app，无配对报错）——环境 → 承载 app key 的定位收口在数据类型上，deploy 建仓库与 delete 定位配对共用；RoleProd / RoleBeta 常量
- `agent_plugin.go` 提供按应用的插件目录、文件、发布和删除回执。GetPlugin 结果携带本次响应的能力回显，不序列化到业务 JSON。
- `agent_binding.go` 提供按绑定的查询、Patch（含 `PatchBindingContext` 支持取消与密值错误脱敏）、原子删除和显式核验。
- `agent_feishu.go` / `agent_feishu_test.go` 封装 `/agent/v1/feishu-registration{,/provision,/credential}` 扫码注册（含组织预检 6 字段与 `LaunchURL()`）、轮询、发布同步与受控凭据更新接口，复用 Agent 响应上限、正文隐藏与凭据错误脱敏，并以离线快照 `testdata/console.feishu.openapi.json` 做 JSON Schema 校验。
- `vault.go` / `vault_test.go` 封装 `/secret/v1/vault` 保险箱元数据查询、创建、版本 CAS 轮换（核验版本号递增与非空 data）、删除及员工自助个人授权接口；提供结构化 `VaultError`（保留 code/target 与脱敏消息）、隔离 `?appRole=` 与 `X-Dry-Run`、强制隐藏 debug 正文且永不封装明文回看。
- `agent_transport.go` 负责响应上限、结构化错误、请求级能力回显。Agent 接口不追加 appRole 查询参数，仅使用请求体 dryRun。目录接口共用 agentEnvelope 和统一错误处理。
- `agent_contract_test.go` 按路径和标准动作选择 testdata 两份公开 OpenAPI 3.1 的请求及响应 Schema，并覆盖凭据脱敏与响应上限。
- `agent_plugin_test.go`: httptest 验证插件字段、嵌套 JSON Schema 保留、空数组、业务/鉴权错误与非法响应。
- `agent_model.go`: AgentModel{Key,Name,Provider,Model,ReasoningEffort,IsMultiModal} 与 ListAgentModels；POST /agent/v1/model + ListResources，仅分页；可选 reasoningEffort 省略，false 保留，空值归一为 []。
- `agent_model_test.go`: httptest 验证模型字段、可选推理参数、多模态布尔值、空列表、业务/鉴权错误和非法回执。
- `agent_runtime.go`: AgentRuntime{Key,Name,Scope,Meta.Online} 与 ListAgentRuntimes；POST /agent/v1/runtime + ListResources，仅分页，成功数组保留 false，空值归一为 []，先判状态再解码。
- `agent_runtime_test.go`: httptest 验证运行服务路由、分页请求、shared/dedicated 与在线/离线响应，鉴权、业务错误和无效数据。
- `agent.go`: Agent 配置创建、列表、详情、版本条件更新、删除与启停层，AgentSummary 为列表概要、Agent 嵌入概要并扩展 prompt/plugins；CreateAgentRequest/Agent 以 appKey 表达应用归属，CreateAgentRequest/CreateAgentPlugin 分离创建输入和 Agent/AgentPlugin 公开响应；Client.CreateAgent/ListAgents/DeleteAgent/GetAgent/SetAgentStatus POST /agent/v1/agent + MakeService.CreateResource/ListResources/DeleteResource/GetResource/UpdateResource，启停仅发送 key/appKey/status 并返回保存后的 Agent；删除仅发送 key/appKey，成功 data 为空对象；复用凭证、Trace 和错误翻译；先判业务状态再解码成功对象或概要数组，不套 Meta DSL 包装。
- `agent_test.go`: httptest 验证 appKey 创建请求与响应、旧 productKey 不出站、可选字段/false 保留、公开响应绑定字段，删除路由、key/appKey 定位、空对象成功回执与鉴权/业务错误，启停只更新 status、响应范围与状态核对，以及列表路由、分页、概要字段、空数组、业务错误对象、冲突、鉴权和无效回执。
- `client.go`: Make Meta Service 的 HTTP 客户端，提供 ErrNotFound / ErrAuthFailed 哨兵（ErrAuthFailed 经 authFailedErr 构造、authFailedCode=990300403）、UniqueConstraintError 类型化错误（409 且 data 带 constraint 的唯一性冲突，经 writeStatusErr 构造、conflictCode=409；其余 409 是业务规则拒绝——prod app 仍有 beta 配对、Relation 仍被 ReferenceField 绑定——服务端 msg 原样返回不套前缀，msg 为空才退回通用「API 错误」）、Client 类型（含 debug/dryRun/headers 字段）、Option 函数选项类型、WithDebug/WithHeaders/WithDryRun/WithAppRole（横切 query ?appRole=prod|beta：选 App 对中操作哪一半，body 里 app key 始终是 prod key、服务端定位实际资源，CLI 不反查 pairAppKey；非 Agent 请求通过 requestURL 追加，path 已带 query 用 & 续接，空串不带）选项、New(baseURL, token, ...Option) 构造函数、App{Key,Name,Type,Meta,Properties}（Role / PairAppKey / HostedEnv / KeyForEnv 方法 + RoleForEnv 包级逆映射：用户面环境 → app 角色，供 WithAppRole 取值）/ Field{Key,Name,Type,Meta,Properties,Validations,Capabilities}（Capabilities 为服务端派生能力位 groupable 列表分组 / aggregable 聚合维度 / sortable / supportsUniqueConstraint，map 透传不做键白名单——键集合由服务端演进、旧版本可缺 aggregable 且缺失≠false；omitempty 仅读路径透传、写路径不发）/ Entity{Key,Name,Type,AppKey,Meta,Properties} / EntityProperties{Fields,UniqueConstraints} / UniqueConstraint{Name,Fields}（Entity 级唯一性约束，底层=唯一索引；omitempty）/ RelationEnd{EntityKey,Cardinality} / RelationProperties / Relation{Key,Name,Type,AppKey,Meta,Properties} / Schema 类型、CreateApp(key, name, properties) / UpdateApp(key, name, properties) / ListApps(page, size, filter) / DeleteApp(key)（key 始终是 prod key，删哪一半由 WithAppRole 选定）/ GetApp(key) / CreateEntity(key, name, appKey, props EntityProperties) / ListEntities(appKey, page, size, filter) / GetEntity(appKey, key) / UpdateEntity(key, name, appKey, props EntityProperties) / DeleteEntity(key, appKey) / CreateRelation(key, name, appKey, props) / UpdateRelation / ListRelations(appKey, ...) / GetRelation(appKey, key) / DeleteRelation(key, appKey) / GetSchema(appKey) 方法（Entity 写收 EntityProperties 与 Relation 写收 RelationProperties 对称，消除「只发 fields」特例）；Get* 经 checkGetResult 收敛存在性，不存在返回 ErrNotFound，其余错误原样返回；do() 为底层 POST（薄封装 request）；request(method, ...) 为任意 HTTP 方法的核心原语（body==nil 时不带请求体与 Content-Type，供 GET 类只读调用如 GetUserInfo 复用；debug 各段先收集再 join 避免无 body 时行尾悬空反斜杠），支持 debug 输出 curl 命令 + 自定义 headers 注入 + 每请求注入 Traceparent/X-Log-Id（internal/trace，trace-id 全程稳定、parent-id 每请求新生成）+ dryRun 时注入横切信号 X-Dry-Run: true（WithDryRun 开启，服务端跑真实流程但 ROLLBACK 不落库；响应结构不变，调用方仍按 code 判定）+ requestURL 按 WithAppRole 追加 ?appRole= 横切 query（NewRequest 与 debug 转储同一份 URL）+ 解码 result 前以轻量探针读 code、命中 authFailedCode 即抛 ErrAuthFailed（横切鉴权识别收口于此），post() 处理写操作（data 以 json.RawMessage 收着不预解，非 200 经 writeStatusErr 翻译）；writeResource 收口 Entity/Relation 的 Create/Update 四个写方法（仅 verb/type/path/properties 不同），metaVersion 常量统一 DSL 版本号；AppDeletionStatus 与 GetAppDeletionStatus(Context) 通过 GET /meta/app/delete-status?appKey=&appRole= 查询异步删除状态，复用认证和追踪头，不发送 X-Make-Target。
- `client_test.go`: 覆盖 CreateApp / DeleteApp / writeStatusErr（409 按 data 形态分流：带 constraint 才是唯一性冲突，其余原样回 msg，空 msg 通用兜底）/ WithAppRole（?appRole= 注入、path 已有 query 时 & 续接、未设不带）/ RoleForEnv（与 HostedEnv 互逆）/ ListApps / WithHeaders / WithDebug / GetApp / GetEntity / GetRelation / TraceHeaders 的单元测试（成功/API错误/空列表/格式错误/自定义头/调试模式 + not-found 业务码/200空data/500/传输错误/解码错误 的 ErrNotFound 区分 + 出站 Traceparent 格式与 X-Log-Id==trace-id 段一致），用 httptest 隔离网络；另覆盖删除状态查询的 GET 路径、appRole、认证、状态解码与业务错误。
- `build.go`: 构建服务（make-build-service）查询层，提供 BuildTask 类型（id/appKey/deploymentVersion/environment/ref/commitSha/commitMessage/status/phase/image/errorCode/errorMessage/createTime/startTime/finishTime，只收录 CLI 呈现所需字段；ID 是 Build→Deploy 全链路关联键）、BuildStatusSuccess/Failed/Canceled 终态常量与 Finished()/Succeeded() 终态判定方法（状态机知识收口 api 层，cmd 不判等状态串；`app deploy --wait` 轮询的停止条件）、GetBuildTask(commitSha, env) 方法（POST /build/v1/build + X-Make-Target: MakeService.GetResource，body {commitSha, environment} 精确查询——同一 commit 可分别推到 beta/production 两仓库各建任务，environment 选定其一，值原样透传由调用方给 EnvBeta 等；网关前缀 /api/make 由 cmd 层补齐）；经 checkGetResult(exists = data.id != 0) 收敛存在性，任务不存在返回 ErrNotFound；供 `app deploy --status/--wait` 用本地 HEAD sha 反查部署进度（服务端另有按任务 ID 的 MakeService.StatusResource 轻量状态接口，支持 tailLines 取运行中日志尾，CLI 轮询频率下暂无必要，留作日志流式的升级路径）
- `build_test.go`: 覆盖 GetBuildTask 的单元测试（请求 target/path/body 与字段解析 / 404 业务码与 200 软空响应均 ErrNotFound / 500 业务错误不映射 not-found / 传输错误）+ Finished/Succeeded 终态判定表测，用 httptest 隔离网络
- `debug.go`: --debug 渲染层。一份结构化素材（debugRequest：method/url/有序 headers/body 或 multipart form）两种渲染：DebugText 是 curl -v 风格（`→ METHOD URL  X-Make-Target` 摘要头 + 两格缩进可复制 curl；`← STATUS  耗时  体积` + 缩进美化 body，stderr 为 TTY 且无 NO_COLOR 时按 HTTP 状态着色），DebugJSON 每请求一个 `{request,response,timing}` 对象（struct 保阅读顺序，非 JSON body 退化为字符串）。WithDebug(on, format) 装配 debugSink，request() 与 integration.go OCR 上传共用同一入口；请求头先收成有序列表再同时喂 http.Request 与转储，杜绝两处漂移；配置列表保留请求，只清理响应 Secret 值，响应体积显示真实字节数
- `debug_test.go`: 覆盖 --debug 文本渲染（摘要头 + 可复制 curl + 缩进 body）、JSON 渲染（{request,response,timing} 形态与字段）、非 JSON 响应体退化、humanBytes 与配置列表 debug 的筛选可见/密钥清理/数值精度/损坏回执兜底测试，走真实 httptest 往返并把 sink 输出抓到 buffer
- `repository.go`: 代码仓库服务（make-repo）调用层，提供 CodeRepo / CodeRepoEnv / CodeRepoMeta / CodeRepoProperties / CodeRepoResource 类型、CreateRepository(appKey) 方法（POST /code/v1/repository?version=<build.Version> + X-Make-Target: MakeService.CreateResource，body {type: Make.Code.Repository, appKey}；version 查询参数是服务端强制升级门禁的依据——缺失即拒绝并提示 makecli update，后续可按具体版本判定，幂等准备租户 Organization 与 preview/production 双环境私有仓库）；仓库按 app 划分（prod/beta 配对各一个，响应带 appRole），CodeRepoResource.CloneURL() 取 properties.env.repository.cloneUrl，缺失退回历史 meta.cloneUrl，找不到返回空串；环境 → 承载 app 由 App.KeyForEnv 定位，本层不再按环境名挑仓库
- `repository_test.go`: 覆盖 CreateRepository（请求体/Header/路径/双环境解析/API错误/传输错误）与 CloneURL 回退的单元测试，用 httptest 隔离网络
- `deployment.go`: 部署服务（make-deployment）调用层。环境词汇单一真相源：用户面 EnvBeta/EnvProduction（beta/production），服务端把 beta 仍以 preview 为 key，ServerEnvKey（beta→preview）/ DisplayEnv（preview→beta）是翻译仅有的两处出入口，Env 选择器接受用户面词汇，cmd 层只说 beta/production。提供 EnvDeployment{Status,BuildTaskID,CommitSha,URL,DeploymentID,DesiredRelease,ActiveRelease} / DeploymentOverview{TenantID,AppKey,Preview,Production}（环境字段用指针，nil = 该环境从未部署；Env(name) 选择器把「环境名→字段」分支收口在类型内部，未知名/缺失环境返回 nil）类型、GetDeploymentOverview(appKey) 方法（POST /deployment/v1/deployment/overview + X-Make-Target: MakeService.GetResource，走 do 原语；业务码 404 → ErrNotFound 表示从未部署，非 200 → 通用「API 错误」，与 CreateRepository 同款三态）；被 cmd/app_info 与 cmd/deploy（deploymentURLFor 成功后带出环境 URL）消费
- `deployment_test.go`: 覆盖 GetDeploymentOverview 的单元测试（双环境解析/单环境缺失为 nil/请求体与 X-Make-Target 断言/404→ErrNotFound/500 不映射 ErrNotFound/990300403→ErrAuthFailed/传输错误/解码错误）+ Env 环境选择器表测（按名选取/未知名与缺失环境 nil），用 httptest 隔离网络
- `promote.go`: 应用环境发布（make-console app-environment）调用层，POST /console/v1/app-environment/product，X-Make-Target 区分动作：PromoteApp(betaKey)（CreateResource，body {key:<betaKey>,type:Make.App,meta,properties:{}}，发起 beta → production 发布——服务端 Temporal 异步流程，固定 beta 最近一次成功部署的版本，同一 beta 运行中重复提交复用当前任务；回执 PromoteRun{PromoteID}，缺失即契约错误；404 → ErrNotFound，其余非 200 通用「API 错误」）、GetPromoteStatus(betaKey, promoteID)（StatusResource，properties.promoteId 精确查本次；经 checkGetResult(exists = state != "") 收敛，空 state → ErrNotFound）；PromoteStatus{PromoteID,Type,State,Step,Message,ProductAppID,PreviewAppID,SourceBuildTaskID,ProductBuildTaskID,Steps[]PromoteStep{Key,Name,State}}（四个 ID 用 json.Number 兼容字符串/数字两形态）+ Finished()/Succeeded() 终态判定（PromoteStateSucceeded 来自文档，Failed/Canceled/Terminated/TimedOut 是 Temporal 执行终止状态；状态机知识收口 api 层）；被 cmd/promote 消费
- `promote_test.go`: 覆盖 PromoteApp（请求 target/path/body 形态、回执解析、缺 promoteId 契约错误、404 → ErrNotFound、业务错误不映射 not-found）+ GetPromoteStatus（请求携带 promoteId、字段解析含 ID 字符串/数字两形态与 steps、空 state → ErrNotFound）+ Finished/Succeeded 终态表测
- `record.go`: Data Service 的 Record CRUD 与聚合层，提供 DeleteRecordResult / SortField{FieldKey,Alias,Order}（FieldKey/Alias 均 omitempty：列表以 fieldKey 引用字段，聚合可以 alias 引用声明的别名，互斥由服务端裁决）/ ListRecordOpts{Fields,Sort,Filter,Page,Size} / GroupField{FieldKey,Granularity,Alias} / AggregateField{FieldKey,Aggregate,Alias} / AggregateOpts{Group,Aggregates,Filter,AggregateFilter,Sort,Page,Size} 类型、CreateRecord(appKey, entityKey, data) / GetRecord(appKey, entityKey, recordID) / UpdateRecord / UpdateRecordsBatch / DeleteRecords / ListRecords / AggregateRecords 方法；请求体使用 appKey/entityKey/fieldKey 标识符；Filter / AggregateFilter 为 CEL 文本，非空时经 expression() 包成 {expression} 发送；ListRecords（/data/v1/record）与 AggregateRecords（/data/v1/aggregate，X-Make-Target 同为 MakeService.ListResources，不扩展词汇表；group 为空即单行全局聚合，aggregates 恒发送由服务端校验非空）共用 listPage 先判断 code，成功时解码行数组与 pagination.total，业务错误保留 msg 和 data.errors 的 path、message、suggestion；UpdateRecordsBatch 走 /data/v1/field 端点，其余走 /data/v1/record；写方法（Create/Update/UpdateBatch）违反唯一性约束时返回 UniqueConstraintError（CreateRecord 走 do、data 以 RawMessage 收着、成功后才解 recordID；Update/UpdateBatch 走 post，409 翻译收口于 client.go writeStatusErr）
- `record_test.go`: 覆盖 CreateRecord / GetRecord / UpdateRecord / UpdateRecordsBatch / DeleteRecords / ListRecords / AggregateRecords 的单元测试（成功/API错误/可选参数/批量路径验证 + 409 唯一性冲突经 do/post 两路均返回 UniqueConstraintError + 聚合请求体 omitempty 形态：count 无 fieldKey、alias 排序无 fieldKey、可选段全省略），用 httptest 隔离网络
- `integration.go`: Integration 服务调用层，提供 OCROptions 类型 + Client.OCR(filename, reader, opts) 方法；multipart 上传 file/business_id/verify_vat 到 /integration/v1/ocr；与 do() 同源注入 Traceparent/X-Log-Id（internal/trace）；自发请求（不走 do），故以 result.Code==authFailedCode 单独判定抛 ErrAuthFailed（与 do 共用 authFailedErr 构造）；6 个 query 参数（coord_restore/specific_pages/crop_complete_image/crop_value_image/merge_digital_elec_invoice/return_ppi）通过 OCROptions.queryString 序列化；data 字段以 map[string]any 透传给上层渲染
- `integration_test.go`: 覆盖 Client.OCR 的单元测试（默认请求/business_id+verify_vat 三态/query 参数序列化/API 错误/传输错误），用 httptest 隔离网络
- `user.go`: 用户身份查询层，提供 UserTenant{ID,TenantName} / UserInfo{ID,Name,Tenant,Valid} 类型、GetUserInfo() 方法（GET /user/v1/info + X-Make-Target: MakeService.GetResource，无 body；网关前缀 /api/make 由 cmd 层补齐）；未登录业务码 notLoggedInCode=401 → ErrAuthFailed（探针也先命中 990300403），非 200 → 通用「API 错误」；Valid 表示当前用户与租户关系是否有效
- `user_test.go`: 覆盖 GetUserInfo 的单元测试（成功解析/401 与 990300403 均返回 ErrAuthFailed/非 200 业务码报错/GET 不带 Content-Type/传输错误），用 httptest 隔离网络；测试数据已脱敏

Client.ForApp 返回共享连接池的不可变副本；已知应用身份的资源方法自动设置 `X-Make-App-Key: <appKey>`，原值透传，不按 appRole 改写；无应用身份时省略。构建任务/日志、CEL 列表与 OCR 可由调用方显式提供作用域，debug 与实际请求头保持一致；app_header_test.go 验证有值/无值、跨应用覆盖、原客户端隔离及全部资源请求，debug_test.go 验证 text/JSON 头部可见性。

JSON、GET 和 OCR multipart 出站请求统一携带 `X-Make-Source: cli`，供服务端识别 CLI 来源；debug 同步展示。

[PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
