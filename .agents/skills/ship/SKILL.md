---
name: ship
description: 发布 qfeius/makecli。使用 $ship 或 $ship beta 发布 Beta，显式使用 $ship stable 发布正式版。
---

# ShipIt — Commit · Push · Tag · Release

## 发布通道

- **`$ship`（默认）= beta 预发布**。tag 形如 `vX.Y.Z-beta.N`，GoReleaser `prerelease: auto` 自动标 GitHub prerelease：只有切了 beta 通道（`makecli settings set channel beta`）的用户能拿到，Homebrew 不更新。安全默认——误发影响面最小、随手可补救。
- **`$ship stable` = 正式发布**。全量用户可见（`/releases/latest` + Homebrew），必须显式说出。
- 用户话语含糊（"ship it"、"发一版"、"release"）→ 默认 beta；明确说「正式」「stable」「production」「发给所有用户」→ stable。

## 团队使用

在仓库根目录执行。用 go.mod 的 module 和 origin 确认目标为 qfeius/makecli，目录可以改名。需要仓库推送和打标签权限、已登录的 gh、项目构建工具及 golangci-lint。先运行 git fetch origin --tags，检查当前分支、上游差异及本地改动。

飞书通知使用 lark-cli 机器人身份。每个克隆首次配置时从团队获取群 ID，运行 `git config --local makecli.shipChatId '<群 ID>'`。发版前检查配置及机器人身份，缺少配置时提示用户，禁止猜测群 ID。仅在发布成功后发送通知。

## Workflow

Execute steps in order. Stop and report on any failure.

### Step 0: Bump skills submodule

二进制经根包 embed.go 的 go:embed 内嵌 `skills/` 子模块的内容，发布前把它推到上游 main 最新，保证每个发布版本 = 打 tag 那一刻的上游 skills，且 tag 记录确切 sha：

```bash
git submodule update --init --remote skills
```

先单独运行 `make vet && make test && golangci-lint run ./...`，全部通过后才允许提交和推送。后续若修改代码，重新验证。

有变化（`git status --short` 出现 `M skills`）则单独提交：
`chore(skills): bump make-platform-skills to <short-sha>`，short-sha 取 `git -C skills rev-parse --short HEAD`。无变化则跳过。

### Step 1: Commit

1. Run `git status` and `git diff` to review changes.
2. If working tree is clean, skip to Step 2.
3. Stage relevant files (prefer explicit filenames over `git add .`). Never stage secrets (.env, credentials).
4. Draft a concise commit message and create the commit via HEREDOC:
   ```bash
   git commit -m "$(cat <<'EOF'
   message here
   EOF
   )"
   ```

### Step 2: Push

Push current branch to remote. If upstream is not set, use `git push -u origin <branch>`.

### Step 3: Tag 计算（按通道分支）

1. 取**语义上最新**的 tag。⚠️ 陷阱：`git tag --sort=-v:refname | head -1` 在未配置 `versionsort.suffix` 时会把 `vX.Y.Z-beta.N` 排在 `vX.Y.Z` 之后（误判为更新）。须列出候选后按 semver 语义比较：同版本号下 beta < 正式。
2. If no tags exist: beta 模式起 `v0.0.1-beta.1`，stable 模式起 `v0.0.1`。
3. 按下表计算新 tag（用户要求 minor/major bump 时作用于基础版本号）：

   | 语义最新 tag | `$ship`（beta） | `$ship stable` |
   |---|---|---|
   | 稳定 `vX.Y.Z` | `vX.Y.(Z+1)-beta.1`（开新系列） | `vX.Y.(Z+1)`（patch bump） |
   | `vX.Y.Z-beta.N` | `vX.Y.Z-beta.(N+1)`（递增） | `vX.Y.Z`（毕业：正式收敛该 beta 系列） |

4. Create an annotated tag: `git tag -a <new-version> -m "<new-version>"`.

### Step 4: Push tags

只推送本次标签 `git push origin refs/tags/<new-version>`。用 gh run list 找到对应标签的 release.yml 运行，确认提交一致，再用 gh run watch --exit-status 等待成功。用 gh release view 核对预发布标志、六个平台包和校验文件。核对 npm 主包与六个平台包的 beta 或 latest 标签和下载链接。遇到分发延迟先重试查询，禁止重复打标签。

Report the final result: commit hash, branch, and new tag.

### Step 5: Changelog + 通知（按通道分支）

#### beta 模式

跳过 CHANGELOG.md 重生成——changelog 属于正式版，毕业发布的区间自然涵盖整个 beta 期的提交。

飞书通知照发并标注 Beta（增量 = 上一个 tag → 新 tag 的提交，翻译为简洁中文）：

```bash
lark-cli im +messages-send \
  --as bot \
  --chat-id "$(git config --local --get makecli.shipChatId)" \
  --markdown "<changelog>"
```

Markdown 格式：
```
**makecli <new-tag> 已发布（Beta 尝鲜版）**

<中文 changelog>

尝鲜：`makecli settings set channel beta && makecli update`
回稳定：`makecli settings set channel stable`
```

#### stable 模式

1. 列出区间提交——区间取「上一个**正式** tag → 新 tag」（**跳过 beta tags**，让区间涵盖整个 beta 期的提交；同时**排除 changelog 自身提交**，避免下次回环）：
   ```bash
   git log <prev-stable-tag>..<new-tag> --no-merges --pretty=format:"%s" | grep -v '^docs(changelog)'
   ```
   若无上一个正式 tag，则取全部提交：`git log <new-tag> --no-merges --pretty=format:"%s" | grep -v '^docs(changelog)'`。

2. **更新 `CHANGELOG.md`**（纯 agent 生成，Keep a Changelog 格式，沿用文件现有风格；仅当根目录存在 `CHANGELOG.md`）：
   - 按 conventional 类型分组：`### Features`(feat) / `### Bug Fixes`(fix) / `### Refactor`(refactor) / `### Documentation`(docs) / `### CI`(ci)；带 `!` 或 `BREAKING` 的归 `### ⚠ Breaking Changes`。
   - 在 `## [Unreleased]` 之后插入新版本段 `## [<new-tag>] - <YYYY-MM-DD>`（日期取今天）。
   - 把 `## [Unreleased]` 段内容清空（保留标题）；其原有人工条目并入新版本段。
   - 每条形如 `- **scope**: 描述`（英文，去掉 conventional 前缀，首字母大写，保留 PR 号 `(#NNN)`）。
   - 更新文件底部链接：`[Unreleased]` 的 compare 改为 `<new-tag>...HEAD`，新增 `[<new-tag>]: https://github.com/qfeius/makecli/releases/tag/<new-tag>`。

3. 提交并推送 CHANGELOG.md（落在分支 HEAD，**不进被 tag 的 commit**，符合「--check 链接指向 main」模型）：
   ```bash
   git add CHANGELOG.md
   git commit -m "docs(changelog): <new-tag>"
   git push origin <branch>
   ```

4. 将 commit 信息翻译/改写为简洁中文 changelog（每条一行，保留 `-` 前缀），通过 lark-cli 发送到飞书 make group：
   ```bash
   lark-cli im +messages-send \
     --as bot \
     --chat-id "$(git config --local --get makecli.shipChatId)" \
     --markdown "<changelog>"
   ```
   Markdown 格式：
   ```
   **makecli <new-tag> 已发布**

   <中文 changelog>
   ```

## Safety

- Never force-push or skip hooks.
- Never tag without pushing commits first.
- Stop and report on any failure.
