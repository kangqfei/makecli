# Agent 配置 Wave 1B

## 行为与协议

- 在原有 YAML 入口处理 Make.AgentSkill 和 Make.Agent，按 App、Entity、Relation、AgentSkill、Agent 的依赖顺序执行。只含旧资源时保持原输出。仅声明 Agent 或 Skill 时跳过实体、关系枚举。
- 按 YAML 所在目录限制本地文件读取，整批检查绑定凭据后才发起请求。通过 Meta 配对定位实际 Beta 键。Agent 请求沿用公开动作和既有请求头。
- Skill 复用确定性归档及发布回执。服务端按排序后的文件路径、媒体类型、长度和文件摘要计算 manifestDigest，单 Markdown 更新会先合并保留的文件。因此比较使用只读预检候选。无变化只刷新作用域锁，发布必须核对新请求 ID、版本和摘要。
- 已有 Agent 只提交漂移标量及声明的单条绑定。每次真实变更沿用上一回执的配置版本。预检使用当前已持久化版本。遇到歧义或 409 停止，不自动重试。
- 公开 Wave 1A 的 AgentCreate 未定义 dryRun，且禁止额外属性。新 Skill 的候选也没有远端键。因此预检时这两类依赖只报告本地计划，不调用真实创建或使用占位键。示例见 [内嵌操作指南](../internal/skillcontent/agent-management.md)。

## 验证范围

新增命令测试走进程内 HTTP 传输，对照公开 Wave 1A OpenAPI 校验 Agent 请求。覆盖旧 JSON 和执行顺序、局部管理、显式解绑、版本冲突、路径与明文防护、锁隔离、失败回执和重复应用。沙箱禁止 TCP 监听，全量竞态测试使用仓库外临时 Go overlay 将测试回环连接替换为管道。真实 Gateway 和 PostgreSQL 未在本轮调用。
