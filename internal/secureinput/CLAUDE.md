# internal/secureinput - 本机 127.0.0.1 一次性安全输入页

高安全、零外部依赖的本机回环一次性密值采集引擎，用于保险箱凭据写入/轮换与飞书自建应用凭据更新，使密值不进入命令行参数、配置文件、日志或大模型对话上下文。

## 成员文件

- `session.go`：核心状态机与回环 HTTP Server（`127.0.0.1:0`、Host 防 DNS Rebinding、双随机令牌 session+CSRF、Origin/Sec-Fetch-Site/JSON Content-Type 校验、CSP nonce 与全套安全响应头、One-Shot 提交与自动销毁、内存缓冲清零）
- `page.go`：零外链内联 HTML/CSS/JS 安全页面（自适应深浅色、核对码与倒计时、生产警示横幅、密码显隐与 UTF-8 字节计数、提交后清空 DOM 并展示脱敏回执）
- `session_test.go`：完整安全防线与生命周期单元测试
