# ZH-0589 / B06 部署回执

## 2026-12-16 区分推送和 Beta 就绪
- 修改 `cmd/deploy.go`、`cmd/deploy_test.go`、`internal/api/deployment.go` 及对应模块说明。
- 普通 deploy 固定 SHA 推送，成功打印 Pushed。两种 --wait 共用超时，在构建成功、Beta Ready、完整 SHA 和构建编号均匹配后打印 Deployed。
- 等待时旧部署和缺失总览继续轮询，查询错误退出 1，失败退出 2，超时退出 124。JSON 进度和回执走 stderr。
- 共享超时错误改用“等待超时”，避免把 Beta 就绪超时误报为构建超时。
- 先用失败测试复现，再通过全量测试、vet、lint、部署竞态测试以及两个发布标签应用补丁后的编译和本地回归。未触发远程部署。
