# ZH-0589 / G05 部署帮助

## 2026-12-16 说明构建任务状态与 Beta 就绪的区别
- 更新 `cmd/deploy.go`、`cmd/deploy_test.go`、`cmd/CLAUDE.md` 和 `docs/CLAUDE.md`。
- `--status` 及 JSON 示例只描述当前 HEAD 的构建任务，`--status --wait` 等待该提交在 Beta 就绪。
- 在参数与示例中引导通过 `makecli app info <appKey>` 核对 Ready 和在线提交。保留 B06 部署逻辑。
- 新增帮助渲染回归测试，先验证旧文案失败，再核对本地 CLI 输出。全量测试、vet 和 lint 均通过。
