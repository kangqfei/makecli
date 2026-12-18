# Agent 与 Skill 声明式 diff / apply 变更说明

## 行为与协议

- 复用现有 `makecli diff -f` 与 `makecli apply -f` 入口支持 `Make.AgentSkill` 与 `Make.Agent`，按 `Make.App` → `Make.Entity` → `Make.Relation` → `Make.AgentSkill` → `Make.Agent` 依赖顺序执行；仅含旧资源时保持原行为和输出不变；仅声明 Agent 或 Skill 时跳过 Entity/Relation 枚举。
- `Make.Agent` 与 `Make.AgentSkill` 的顶层 YAML 字段执行严格白名单校验（仅允许 `type`、`key`、`name`、`appKey`、`properties`，拒绝拼写错误或 null 键回退至本地 `app.yaml`）；相对路径输入逐级拒绝符号链接，并在发起任何网络请求前完成整批明文凭据扫描。
- 写入前完成全部目标 Beta 应用身份解析与去重（拦截主/Beta 别名指向同一 Agent、或多逻辑 `skillKey` 指向同一远端插件的冲突宣言）；仅从作用域锁文件解析的 `skillKey` 在绑定或 `state: absent` 解绑前均先经远端 `GetPlugin` 核验其类型为 `skill`。
- `Make.Agent` 创建仅在收到合法 JSON 业务 404 信封（`HTTP 404` + `code == 404` + 包含 `msg` 字段 + `data.reason == not_found`）后再经精确过滤的 `ListAgents` 严格确认返回完整空列表（`HTTP 200`、`code == 200`、精确大小写且无重复/未知字段、包含 `msg`、非 null 空数组 `data`、`pagination.page == 1`、`pagination.size >= 1` 且 `total == 0`）时触发，网关 HTML 404、残缺响应或列表确认异常一律停止；已有 Agent 更新按「停用优先 → 标量与绑定变更 → 启用置后」执行，每步串联上一次回执的 `configVersion.id`，绑定失败时不会提前启用 Agent。
- 作用域锁文件（默认 `.make/agent-skills.lock.json`）统一按实际 Beta 应用实例归一化作用域，为批次内每个待管理键维护独立不可变比较基准，并在 Agent 创建/绑定/解绑前复核关联映射；读写执行 UTF-8 与 1 MiB 双向容量限制；写入时锚定父目录句柄并在加锁前后校验伴随锁文件身份（禁止符号链接及硬链接别名）与临时数据文件身份及内容完整性，通过内核文件锁（Unix `flock` / Windows `LockFileEx`，进程异常退出自动释放）序列化合并并原子替换；实际发生远端发布后若回读或落盘失败，在结构化错误与终端文本中均保留 `pluginKey`、`version`、`manifestDigest` 与 `requestId` 供人工恢复（远端内容未变化仅补写本地锁时无新发布 `requestId`）。
- `AgentCreate` 公开契约不支持 `dryRun`，新建 Agent 与尚未发布的同批新 Skill 在 `--dry-run` 下仅输出本地计划，不触发真实创建或使用占位键。示例见 [内嵌操作指南](../internal/skillcontent/agent-management.md)。

## 验证范围

- 进程内 HTTP 传输单测对照公开 OpenAPI 契约验证所有声明式请求 Schema 与逐路径请求头白名单。
- 覆盖混合清单顺序、平台路由 404 二次消歧、顶层字段拼写/空串/YAML 别名拦截、跨主/Beta 不同 `appID` 作用域归一化与冲突拦截、非 Skill 锁映射拒绝解绑、独立 Agent 并发解绑前锁复核、先绑后启顺序、明文凭据零外发、锁文件 1 MiB 写入上限与 UTF-8 校验、伴随锁符号链接/硬链接拒绝、goroutine 并发写入、真实多进程同时竞争（多作用域合并与同键冲突）、Unix `SIGKILL` 子进程崩溃后锁自动恢复，以及发布回读/锁落盘失败的恢复元数据保留。
- **验证边界**：上述自动测试覆盖本地进程内协议校验、真实子进程文件锁竞争与跨平台编译，不替代真实线上联调及原生 Windows 主机上的 `LockFileEx` 运行时验证。
