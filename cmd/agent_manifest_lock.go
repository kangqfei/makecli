// Skill 的逻辑键只在同一后端、租户和实际 Beta 应用内有效。锁中不保存凭据、清单正文或服务端回执。
// 每个待管理键在批次开始时保留独立不可变比较基准；写入通过内核文件锁序列化，进程异常退出自动释放，无残留目录锁。
package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/config"
)

const skillLockWaitTimeout = 5 * time.Second

type skillLockEntry struct {
	PluginKey      string `json:"pluginKey"`
	Version        int    `json:"version"`
	ManifestDigest string `json:"manifestDigest"`
}

type skillLock struct {
	path     string
	baseline map[string]map[string]skillLockEntry
	Version  int                                  `json:"version"`
	Scopes   map[string]map[string]skillLockEntry `json:"scopes"`
}

func cloneLockScopes(src map[string]map[string]skillLockEntry) map[string]map[string]skillLockEntry {
	out := make(map[string]map[string]skillLockEntry, len(src))
	for scope, entries := range src {
		out[scope] = maps.Clone(entries)
	}
	return out
}

func skillScope(c *api.Client, endpoint clientEndpoint, meta *api.App, beta string) (string, error) {
	u, err := url.Parse(endpoint.server)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid Make server origin")
	}
	// X-Tenant-ID 与实际请求一致。普通 OAuth 工程也可通过 Meta 的全局应用实例 ID 区分租户。
	// 缺少这两种提示时，读取当前租户；不能将多个未知租户折叠进同一个默认作用域。
	hint := endpoint.tenant
	if hint == "" {
		for _, field := range []string{"tenantID", "tenantId", "appID"} {
			if value, ok := meta.Meta[field].(string); ok && value != "" {
				hint = field + "=" + value
				break
			}
		}
	}
	if hint == "" {
		info, err := c.GetUserInfo()
		if err != nil {
			return "", fmt.Errorf("resolve Skill lock tenant: %w", err)
		}
		if info.Tenant.ID == "" || !info.Valid {
			return "", fmt.Errorf("cannot resolve tenant for Skill lock")
		}
		hint = info.Tenant.ID
	}
	return strings.Join([]string{endpoint.context, strings.ToLower(u.Scheme + "://" + u.Host), url.QueryEscape(hint), url.QueryEscape(beta)}, "|"), nil
}

func loadSkillLock(path string) (*skillLock, error) {
	lock := &skillLock{
		path:     path,
		Version:  1,
		Scopes:   make(map[string]map[string]skillLockEntry),
		baseline: make(map[string]map[string]skillLockEntry),
	}
	root, base, _, err := openNoSymlinkParent(path, false)
	if errors.Is(err, os.ErrNotExist) {
		return lock, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	st, err := root.Lstat(base)
	if errors.Is(err, os.ErrNotExist) {
		return lock, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("skill lock must be a regular file")
	}
	raw, err := readPackageInput(root, base, maxSkillLockBytes)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var saved skillLock
	if dec.Decode(&saved) != nil || dec.Decode(new(any)) != io.EOF || saved.Version != 1 || saved.Scopes == nil {
		return nil, fmt.Errorf("invalid Skill lock %s", path)
	}
	for scope, entries := range saved.Scopes {
		if scope == "" || entries == nil {
			return nil, fmt.Errorf("invalid Skill lock scope in %s", path)
		}
		for key, entry := range entries {
			if key == "" || !validPluginKey(entry.PluginKey) || entry.Version < 1 || !digestPattern.MatchString(entry.ManifestDigest) {
				return nil, fmt.Errorf("invalid Skill lock entry in %s", path)
			}
		}
	}
	saved.path = path
	saved.baseline = cloneLockScopes(saved.Scopes)
	return &saved, nil
}

// checkUnchanged 在发起远端发布前对比当前磁盘锁与本批次初始快照，避免对已被其他进程修改映射的目标继续发布。
func (l *skillLock) checkUnchanged(scope, key string) error {
	current, err := loadSkillLock(l.path)
	if err != nil {
		return err
	}
	expected := l.baseline[scope][key]
	if other := current.Scopes[scope][key]; other != expected {
		return fmt.Errorf("skill lock mapping changed concurrently for %s", key)
	}
	return nil
}

func (l *skillLock) remember(scope, key string, entry skillLockEntry) error {
	expected := l.baseline[scope][key]
	if expected == entry && l.Scopes[scope][key] == entry {
		return nil
	}
	parentRoot, baseName, resolvedDir, err := openNoSymlinkParent(l.path, true)
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()

	lockFileName := baseName + ".lock"
	lockFile, err := openLockGuardFile(parentRoot, lockFileName)
	if err != nil {
		return fmt.Errorf("open Skill lock guard: %w", err)
	}
	defer func() { _ = lockFile.Close() }()

	unlock, err := lockSkillFile(lockFile, skillLockWaitTimeout)
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()

	resolvedPath := filepath.Join(resolvedDir, baseName)
	current, err := loadSkillLock(resolvedPath)
	if err != nil {
		return err
	}
	// 始终与本批次该键的独立不可变基准比较，避免同批次写入其他键时刷新尚未处理键的比较基准。
	if other := current.Scopes[scope][key]; other != expected && other != entry {
		return fmt.Errorf("skill lock mapping changed concurrently for %s", key)
	}
	if current.Scopes[scope] == nil {
		current.Scopes[scope] = make(map[string]skillLockEntry)
	}
	current.Scopes[scope][key] = entry

	// encoding/json 按字符串键排序。CreateTemp 在同目录创建 0600 文件，替换前关闭句柄。
	tmp, err := os.CreateTemp(resolvedDir, ".agent-skills-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	err = enc.Encode(current)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := config.ReplaceFile(tmp.Name(), resolvedPath); err != nil {
		return err
	}
	// 仅推进当前键的基准与内存映射，绝不覆盖同批次尚未处理的其他键基准。
	if l.Scopes[scope] == nil {
		l.Scopes[scope] = make(map[string]skillLockEntry)
	}
	if l.baseline[scope] == nil {
		l.baseline[scope] = make(map[string]skillLockEntry)
	}
	l.Scopes[scope][key] = entry
	l.baseline[scope][key] = entry
	return nil
}

// openLockGuardFile 在部分系统（如 macOS APFS）并发执行 openat(O_CREAT|O_NOFOLLOW)
// 首次创建同名锁文件时可能短暂返回 ENOENT，对短暂 ENOENT 重试以稳定打开锁文件。
func openLockGuardFile(parentRoot *os.Root, name string) (*os.File, error) {
	var f *os.File
	var err error
	for range 5 {
		f, err = parentRoot.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			return f, err
		}
		time.Sleep(time.Millisecond)
	}
	return f, err
}
