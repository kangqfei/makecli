# Bug-00002343 应用 Skill 支持公开 GitHub 链接

TC-149 的三种链接此前都进入了本地目录遍历。现在命令先区分本地路径和 GitHub 来源，裸相对路径仍按本地处理。

- `validate` 匿名读取指定提交的整个技能目录，不调用 Make 或本机 Git 程序。检查路径、文件、入口和明文凭据，输出固定提交链接与候选目录。支持 TUN 的 `198.18.0.0/15` 虚拟 DNS 地址，固定校验 github.com 证书并要求 TLS 1.2 或更高版本。
- `push` 始终使用服务端 GitHub 导入。目录和入口链接都替换整包，更新按新旧清单展示增改删。仅 GitHub 写入和预检使用 45 秒客户端超时。
- `Make.AgentSkill` 支持 `properties.url`，与 `path` 互斥。可用 `expectedManifestDigest` 或命令行 `--expected-manifest-digest` 固定审阅内容，保留原锁格式。
- 测试覆盖匿名 Git 协议、来源消歧、文件与下载限制、发布回执、摘要漂移、声明式锁和公开 API 契约。
