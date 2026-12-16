/**
 * [INPUT]: 依赖 net/http、regexp、time、archive/tar、archive/zip、compress/gzip、encoding/json、github.com/Masterminds/semver/v3；依赖同包 checksum.go 的 fetchChecksums/verifyChecksum 做完整性校验、install_method.go 的 detectInstallMethod/applyViaPackageManager 做安装方式分流
 * [OUTPUT]: 对外提供 CheckLatest / ListReleases / NormalizeTag / GetRelease / BaseVersion / CompareVersions / Apply 函数、Release / Asset 结构体
 * [POS]: internal/update 的核心引擎，被 cmd/update.go 消费；Apply 先按安装方式分流（npm/pnpm 安装交还包管理器），裸二进制校验 SHA-256 后直接解压到安装目录的独立暂存文件，Unix 单次改名，Windows 备份后替换
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
)

// -----------------------------------------------------------------------
// 数据结构
// -----------------------------------------------------------------------

// Release 表示 GitHub Releases API 返回的版本
type Release struct {
	TagName     string  `json:"tag_name"`
	Name        string  `json:"name"`
	PublishedAt string  `json:"published_at"`
	Prerelease  bool    `json:"prerelease"`
	HTMLURL     string  `json:"html_url"`
	Assets      []Asset `json:"assets"`
}

// Asset 表示 release 中的单个可下载文件
type Asset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// -----------------------------------------------------------------------
// GitHub API 基础 URL（可在测试中替换）
// -----------------------------------------------------------------------

var apiBaseURL = "https://api.github.com"

// metaClient 用于元数据 JSON 请求（latest / list / tag），带超时以约束后台刷新。
// 注意：二进制下载（download）不复用此 client，避免大文件被超时打断。
var metaClient = &http.Client{Timeout: 10 * time.Second}

// downloadClient 用于大归档下载：不设一刀切 Timeout（会截断慢但有进展的大文件），
// 仅用 ResponseHeaderTimeout 约束「服务端迟迟不响应头」，避免下载在卡死时无限挂起。
var downloadClient = &http.Client{
	Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second},
}

// renameFile 抽出 os.Rename 作为 seam，便于测试注入失败以验证 installBinary 的回滚路径。
var renameFile = os.Rename

// -----------------------------------------------------------------------
// 公开 API
// -----------------------------------------------------------------------

// CheckLatest 查询 GitHub 最新 release，返回 release 信息和是否有更新。
//
//	includePrerelease=false → GET /releases/latest：GitHub 服务端契约只返回
//	  最新的非 prerelease、非 draft release（stable 通道）
//	includePrerelease=true  → GET /releases 列表取 semver 最高者（beta 通道；
//	  候选天然含稳定版，稳定版反超 beta 时自动收敛回 stable）
func CheckLatest(currentVersion string, includePrerelease bool) (*Release, bool, error) {
	release, err := latestRelease(includePrerelease)
	if err != nil {
		return nil, false, err
	}
	return release, isNewer(currentVersion, release.TagName), nil
}

// latestRelease 按通道语义取最新 release
func latestRelease(includePrerelease bool) (*Release, error) {
	if !includePrerelease {
		url := apiBaseURL + "/repos/qfeius/makecli/releases/latest"
		var release Release
		status, err := fetchJSON(url, &release)
		if err != nil {
			return nil, fmt.Errorf("failed to check for updates: %w", err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("failed to check for updates: HTTP %d", status)
		}
		return &release, nil
	}

	releases, err := ListReleases(100)
	if err != nil {
		return nil, err
	}
	if r := maxSemverRelease(releases); r != nil {
		return r, nil
	}
	return nil, fmt.Errorf("failed to check for updates: no valid releases")
}

// maxSemverRelease 返回 tag 为合法 semver 的最高版本 release（含预发布段；非法
// tag 跳过）。列表按 created_at 倒序，但乱序补发旧版 tag 时时间序不可靠，故显式
// 取 semver 最大而非首元素。
func maxSemverRelease(releases []Release) *Release {
	var best *Release
	var bestV *semver.Version
	for i := range releases {
		v, err := semver.NewVersion(strings.TrimPrefix(releases[i].TagName, "v"))
		if err != nil {
			continue
		}
		if bestV == nil || v.GreaterThan(bestV) {
			best, bestV = &releases[i], v
		}
	}
	return best
}

// IsPrerelease 判定版本是否带 semver 预发布段（v0.6.0-beta.1 → true）。
// DEV / 非法 semver → false。
func IsPrerelease(version string) bool {
	v, err := semver.NewVersion(strings.TrimPrefix(version, "v"))
	if err != nil {
		return false
	}
	return v.Prerelease() != ""
}

// ListReleases 拉取最近 limit 条 release（按 created_at 倒序）
func ListReleases(limit int) ([]Release, error) {
	url := fmt.Sprintf("%s/repos/qfeius/makecli/releases?per_page=%d", apiBaseURL, limit)

	var releases []Release
	status, err := fetchJSON(url, &releases)
	if err != nil {
		return nil, fmt.Errorf("failed to list releases: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("failed to list releases: HTTP %d", status)
	}

	return releases, nil
}

// NormalizeTag 将输入归一化为带 v 前缀的合法 semver tag。
//
//	"v0.2.0"          → "v0.2.0"
//	"0.2.0"           → "v0.2.0"
//	"1.0.0-beta.1"    → "v1.0.0-beta.1"
//	非法 semver 返回 error。
func NormalizeTag(input string) (string, error) {
	stripped := strings.TrimPrefix(input, "v")
	if stripped == "" {
		return "", fmt.Errorf("invalid version %q: empty", input)
	}
	if _, err := semver.StrictNewVersion(stripped); err != nil {
		return "", fmt.Errorf("invalid version %q: %w", input, err)
	}
	return "v" + stripped, nil
}

// GetRelease 按 tag 拉取指定 release。tag 必须是规范化形式（带 v 前缀）。
//
//	404 → "release {tag} not found"
//	其他非 200 → "failed to fetch release {tag}: HTTP {code}"
func GetRelease(tag string) (*Release, error) {
	url := fmt.Sprintf("%s/repos/qfeius/makecli/releases/tags/%s", apiBaseURL, tag)

	var release Release
	status, err := fetchJSON(url, &release)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch release %s: %w", tag, err)
	}
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("release %s not found", tag)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch release %s: HTTP %d", tag, status)
	}
	return &release, nil
}

// CompareVersions 比较 target 与 current 的 semver 大小：
//
//	target > current  →  1
//	target == current →  0
//	target < current  → -1
//
// 若 current 解析失败（DEV / dirty / 非法），返回 1 — 视为「current 永远旧」，
// 这样调用方的「降级保护」对 DEV 构建自然失效。
func CompareVersions(target, current string) int {
	tgt, err := semver.NewVersion(strings.TrimPrefix(target, "v"))
	if err != nil {
		// target 应已被 NormalizeTag 校验过；保险返回 0
		return 0
	}
	cur, err := semver.NewVersion(strings.TrimPrefix(current, "v"))
	if err != nil {
		return 1
	}
	return tgt.Compare(cur)
}

// fetchJSON 发送 GET 请求并将响应体解码到 target。
// 返回 HTTP 状态码（供调用方做语义化错误映射，如 404→"not found"）。
// 网络错误返回 (0, err)；非 200 状态返回 (code, nil)，body 不解码；
// 200 但 JSON 解析失败返回 (200, err)。
func fetchJSON(url string, target any) (int, error) {
	resp, err := metaClient.Get(url)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}

	if err := json.NewDecoder(resp.Body).Decode(target); err != nil {
		return resp.StatusCode, err
	}
	return resp.StatusCode, nil
}

// Apply 下载指定 release 的 asset 并替换当前二进制
func Apply(release *Release) error {
	version := strings.TrimPrefix(release.TagName, "v")

	// 包管理器安装的二进制交还给包管理器升级，不原地替换
	if m := detectInstallMethod(); m != InstallBinary {
		return applyViaPackageManager(m, version)
	}

	asset, err := findAsset(release.Assets, version)
	if err != nil {
		return err
	}

	// 下载 tar.gz
	archivePath, err := download(asset.BrowserDownloadURL)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(archivePath) }()

	// 完整性校验：拉取 checksums.txt 并比对下载归档的 SHA-256。
	// fail-closed —— 任何缺失/不符都在替换二进制前终止，运行中的二进制不受影响。
	checksums, err := fetchChecksums(release.Assets)
	if err != nil {
		return err
	}
	if err := verifyChecksum(archivePath, checksums, asset.Name); err != nil {
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to locate current binary: %w", err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return fmt.Errorf("failed to resolve symlink: %w", err)
	}
	return installBinary(archivePath, asset.Name, exe)
}

// -----------------------------------------------------------------------
// 内部实现
// -----------------------------------------------------------------------

// assetName 拼接当前运行平台对应的 asset 文件名
func assetName(version string) string {
	return assetNameFor(version, runtime.GOOS, runtime.GOARCH)
}

// assetNameFor 按指定平台拼接 asset 文件名。归档格式与 .goreleaser.yml 对齐：
// windows 用 .zip，其余用 .tar.gz。goos 注入便于跨平台单测。
func assetNameFor(version, goos, goarch string) string {
	ext := "tar.gz"
	if goos == "windows" {
		ext = "zip"
	}
	return fmt.Sprintf("makecli_%s_%s_%s.%s", version, goos, goarch, ext)
}

// findAsset 从 assets 列表中匹配当前平台
func findAsset(assets []Asset, version string) (*Asset, error) {
	target := assetName(version)
	for i := range assets {
		if assets[i].Name == target {
			return &assets[i], nil
		}
	}
	return nil, fmt.Errorf("no release available for %s/%s", runtime.GOOS, runtime.GOARCH)
}

// download 下载 URL 内容到临时文件，返回临时文件路径
func download(url string) (string, error) {
	resp, err := downloadClient.Get(url)
	if err != nil {
		return "", fmt.Errorf("failed to download: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to download: HTTP %d", resp.StatusCode)
	}

	tmp, err := os.CreateTemp("", "makecli-update-*")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file: %w", err)
	}
	defer func() { _ = tmp.Close() }()

	if _, err := io.Copy(tmp, resp.Body); err != nil {
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("failed to save download: %w", err)
	}

	return tmp.Name(), nil
}

// extractBinary 从归档中提取 makecli 二进制到临时文件，按 assetName 的扩展名分派：
// .zip（Windows）走 extractFromZip，其余走 extractFromTarGz。
// 分派依据必须是 release asset 名而非磁盘路径——download() 落盘的临时文件无扩展名。
func extractBinary(archivePath, assetName, dir string) (string, error) {
	if strings.HasSuffix(assetName, ".zip") {
		return extractFromZip(archivePath, dir)
	}
	return extractFromTarGz(archivePath, dir)
}

// isMakecliBinary 判定归档内某条目是否为目标二进制（忽略目录前缀与 .exe 后缀）。
func isMakecliBinary(name string) bool {
	base := filepath.Base(name)
	return base == "makecli" || base == "makecli.exe"
}

// writeBinaryTemp 把 r 落到一个可执行临时文件，返回路径。
func writeBinaryTemp(dir string, r io.Reader) (string, error) {
	tmp, err := os.CreateTemp(dir, ".makecli-bin-*")
	if err != nil {
		return "", err
	}
	_, err = io.Copy(tmp, r)
	if err == nil {
		err = tmp.Chmod(0755)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("failed to extract binary: %w", err)
	}
	return tmp.Name(), nil
}

// extractFromTarGz 从 tar.gz 归档中提取 makecli 二进制
func extractFromTarGz(archivePath, dir string) (string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("failed to decompress: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("failed to read archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || !isMakecliBinary(hdr.Name) {
			continue
		}
		return writeBinaryTemp(dir, tr)
	}

	return "", fmt.Errorf("makecli binary not found in archive")
}

// extractFromZip 从 zip 归档（Windows）中提取 makecli 二进制
func extractFromZip(archivePath, dir string) (string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return "", fmt.Errorf("failed to open zip: %w", err)
	}
	defer func() { _ = zr.Close() }()

	for _, file := range zr.File {
		if file.FileInfo().IsDir() || !isMakecliBinary(file.Name) {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return "", fmt.Errorf("failed to read archive: %w", err)
		}
		path, err := writeBinaryTemp(dir, rc)
		_ = rc.Close()
		return path, err
	}

	return "", fmt.Errorf("makecli binary not found in archive")
}

// installBinary 直接解压到 exe 同目录，每次安装只清理自己的暂存文件。
func installBinary(archivePath, assetName, exe string) error {
	stage, err := extractBinary(archivePath, assetName, filepath.Dir(exe))
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("permission denied, try: sudo makecli update")
	}
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(stage) }()

	if runtime.GOOS == "windows" {
		return installWithBackup(stage, exe)
	}
	// Unix 可直接替换正在运行的文件，其他进程始终能从原路径启动。
	if err := renameFile(stage, exe); err != nil {
		return fmt.Errorf("failed to install new binary: %w", err)
	}
	return nil
}

// installWithBackup 在 Windows 上先移走运行中的 exe，失败时恢复原文件。
func installWithBackup(stagePath, exe string) error {
	backupPath := exe + ".old"

	if err := renameFile(exe, backupPath); err != nil {
		return fmt.Errorf("failed to backup current binary: %w", err)
	}

	if err := renameFile(stagePath, exe); err != nil {
		// 安装失败，尝试回滚备份
		if rbErr := renameFile(backupPath, exe); rbErr != nil {
			return fmt.Errorf("failed to install new binary: %w; rollback failed: %v; "+
				"your previous binary is preserved at %s — restore it manually: mv %s %s",
				err, rbErr, backupPath, backupPath, exe)
		}
		return fmt.Errorf("failed to install new binary (rolled back): %w", err)
	}

	_ = os.Remove(backupPath)

	return nil
}

// SetAPIBaseURLForTest 替换 GitHub API 基础 URL，返回原值用于恢复。仅供测试使用。
func SetAPIBaseURLForTest(url string) string {
	old := apiBaseURL
	apiBaseURL = url
	return old
}

// git describe --tags --always --dirty 的提交距离在 semver 中会被当成预发布段。
// 只识别 Make 发布标签后的构建后缀，保留 beta.N 参与排序。
var describeVersion = regexp.MustCompile(`^(v?[0-9]+\.[0-9]+\.[0-9]+(?:-beta\.[0-9]+)?)(?:-[0-9]+-g[0-9a-f]+(?:-dirty)?|-dirty)$`)

// BaseVersion 返回检查更新时使用的基准标签。展示和显式指定版本安装仍用完整版本。
func BaseVersion(current string) string {
	return describeVersion.ReplaceAllString(current, "$1")
}

func isNewer(current, remote string) bool {
	return CompareVersions(remote, BaseVersion(current)) > 0
}
