# Agent 与 Skill 声明式 diff / apply 变更说明

## 行为与协议

- 复用现有 `makecli diff -f` 与 `makecli apply -f` 入口支持 `Make.AgentSkill` 与 `Make.Agent`，按 `Make.App` → `Make.Entity` → `Make.Relation` → `Make.AgentSkill` → `Make.Agent` 依赖顺序执行；仅含旧资源时保持原行为和输出不变；仅声明 Agent 或 Skill 时跳过 Entity/Relation 枚举。
- `Make.Agent` 与 `Make.AgentSkill` 的顶层 YAML 字段执行严格白名单校验（仅允许 `type`、`key`、`name`、`appKey`、`properties`，拒绝拼写错误或 null 键回退至本地 `app.yaml`）；相对路径输入逐级拒绝符号链接，并在发起任何网络请求前完成整批明文凭据扫描。
- 写入前完成全部目标 Beta 应用身份解析与去重（拦截主/Beta 别名指向同一 Agent、或多逻辑 `skillKey` 指向同一远端插件的冲突宣言）；仅从作用域锁文件解析的 `skillKey` 在绑定或 `state: absent` 解绑前均先经远端 `GetPlugin` 核验其类型为 `skill`。
- `Make.Agent` 创建仅在收到合法 JSON 业务 404 信封（`HTTP 404` + `code == 404` + `data.reason == not_found`）时触发，网关 HTML 404 或残缺错误响应一律停止；已有 Agent 更新按「停用优先 → 标量与绑定变更 → 启用置后」执行，每步串联上一次回执的 `configVersion.id`，绑定失败时不会提前启用 Agent。
- 作用域锁文件（默认 `.make/agent-skills.lock.json`）为批次内每个待管理键维护独立不可变比较基准，写入时通过内核文件锁（Unix `flock` / Windows `LockFileEx`，进程异常退出自动释放）序列化合并并原子替换，落盘失败时保留已发布 `pluginKey`、`version`、`manifestDigest` 与 `requestId` 供人工恢复。
- `AgentCreate` 公开契约不支持 `dryRun`，新建 Agent 与尚未发布的同批新 Skill 在 `--dry-run` 下仅输出本地计划，不触发真实创建或使用占位键。示例见 [内嵌操作指南](../internal/skillcontent/agent-management.md)。

## 验证范围

- 进程内 HTTP 传输单测对照公开 OpenAPI 契约验证所有声明式请求 Schema 与逐路径请求头白名单。
- 覆盖混合清单顺序、非业务 404 拦截、顶层字段拼写拦截、跨主/Beta 别名及多逻辑键远端去重、非 Skill 锁映射拒绝解绑、先绑后启顺序、明文凭据零外发、同批次多键交错并发冲突、多进程竞争与 `SIGKILL` 崩溃后锁自动恢复，以及远端发布成功后本地锁写入失败的恢复元数据保留。
