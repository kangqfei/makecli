# internal/update/
> L2 | 父级: /CLAUDE.md

## 成员清单
- `update.go`: 自更新引擎，CheckLatest(current, includePrerelease) 双通道查询——false 走 /releases/latest（GitHub 服务端过滤 prerelease/draft，stable 通道），true 走 /releases 列表经 maxSemverRelease 取 semver 最高（非法 tag 跳过、候选含稳定版，beta 通道）；ListReleases 拉取最近 N 条 release、GetRelease 按 tag 精确查询、NormalizeTag 规范化版本号、CompareVersions 比较版本（DEV current 视为永远旧）、IsPrerelease 判定预发布段（DEV/非法 → false，不做 beta 白名单）、Apply 先经 detectInstallMethod 分流（npm/pnpm 安装交还包管理器）再下载→**校验 SHA-256**→解压（按 asset 名分派 zip/tar.gz）→安装；内部 fetchJSON 抽出 GET/解码/状态码共享；BaseVersion 提取 git describe 本地构建的 stable 或 beta.N 基准标签，isNewer 用该标签比较最新版本，显式安装指定版本仍按完整版本判断、latestRelease 通道分支收口、download/extractBinary 流水线；installBinary 在解析符号链接后的安装目录中创建独立暂存文件并直接解压。Unix 通过一次 rename 替换，Windows 由 installWithBackup 先备份后安装，失败时回滚，回滚失败时保留备份并提示手动恢复。renameFile 供测试注入失败；导出 SetAPIBaseURLForTest 供 cmd 层测试替换 API URL；metaClient（http.Client+10s 超时）约束元数据请求，下载不复用
- `lock.go`、`lock_unix.go`、`lock_windows.go` 共同实现 WithLock。CLI 更新和全局 Skills 写命令独占用户主目录下的 `~/.make/update.lock`，配置目录与 profile 不改变锁路径。Unix 使用非阻塞 flock，Windows 使用非阻塞 LockFileEx。进程退出或关闭句柄时释放锁，保留文件以保持锁定对象一致。
- `install_method.go`: 安装方式感知，detectInstallMethod 解析 exe 真实路径 → installMethodFromPath 按路径段分类（含 node_modules 即包管理器安装；".pnpm" 段或 "pnpm/store" 归 pnpm，其余归 npm；反斜杠统一为 "/" 兼容 Windows），packageManagerCommand 拼 `npm install -g` / `pnpm add -g` 指定版本，applyViaPackageManager 经 runCommand seam 执行并在 PATH 缺失/失败时给出可复制命令；导出 NpmPackage 常量与 InstallMethod 枚举
- `checksum.go`: 供应链完整性闸门，挡在 download 与 installBinary 之间；fetchChecksums 拉取 release 的 checksums.txt（短超时 checksumsClient，资产缺失即 fail-closed）、verifyChecksum 纯函数比对归档 SHA-256 与 GoReleaser 格式（"<hex><两空格><文件名>"，大小写不敏感）；任何缺失/不符均返回 error，绝不替换运行中的二进制
- `update_test.go`: 覆盖 isNewer（含本地构建与基准版本） / assetName / findAsset / CheckLatest（stable 与 includePrerelease：取最高含 beta.N 数值排序 / 稳定反超 / 非法 tag 跳过 / 全非法报错）/ IsPrerelease / ListReleases / NormalizeTag / GetRelease / CompareVersions 的单元测试，用 httptest 隔离网络
- `checksum_test.go`: 覆盖 verifyChecksum（正确/错误/文件名缺失/空内容）、fetchChecksums（存在/资产缺失/非200）、Apply 端到端 fail-closed（缺 checksums 资产 / 文件名缺失 / hash 不符均不替换二进制），用 httptest + t.TempDir + 内存构造 tar.gz
- `platform_test.go`: 覆盖 assetNameFor 跨平台格式（windows=zip）、extractBinary 从 zip 提取 makecli.exe、download→extractBinary 全链路（临时文件无扩展名，分派必须依据 asset 名）、downloadClient 用 ResponseHeaderTimeout 而非硬 Timeout
- `install_method_test.go`: 覆盖 installMethodFromPath 路径分类表（裸/npm/pnpm 双布局/Windows 反斜杠/目录名恰含 pnpm 不误判）、packageManagerCommand、applyViaPackageManager 经 seam 的委托与错误包装
- `install_test.go`: 覆盖 installBinary 同目录独立暂存、替换失败保留原文件与暂存清理，以及 installWithBackup 回滚成功和回滚失败恢复提示，通过 renameFile seam 注入失败，exe 用 t.TempDir 隔离

[PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
