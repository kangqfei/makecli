## 2026-12-18 · app redeploy

- 新增 cmd/redeploy.go 和 internal/api/redeploy.go，按角色定位应用，调用 Console 创建重建或只读查询最新构建。
- cmd/app.go 注册命令并提取应用键解析，变量、自动化和重建共用 --app 优先、清单兜底的规则。
- cmd/deploy.go 共享就绪检查，重建按任务编号和提交核对部署，超时保留回执，不推代码或额外应用配置。
- cmd/redeploy_test.go 覆盖创建与查询分流、配对、错误、超时和并发构建，README 和模块文档同步说明用法。
