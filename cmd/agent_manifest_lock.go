// Skill 的逻辑键只在同一后端、租户和实际 Beta 应用内有效。锁中不保存凭据、清单正文或服务端回执。
package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/config"
)

type skillLockEntry struct {
	PluginKey      string `json:"pluginKey"`
	Version        int    `json:"version"`
	ManifestDigest string `json:"manifestDigest"`
}

type skillLock struct {
	path    string
	Version int                                  `json:"version"`
	Scopes  map[string]map[string]skillLockEntry `json:"scopes"`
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
	lock := &skillLock{path: path, Version: 1, Scopes: make(map[string]map[string]skillLockEntry)}
	dir := filepath.Dir(path)
	if st, err := os.Lstat(dir); err == nil && !st.IsDir() {
		return nil, fmt.Errorf("skill lock parent must be a directory, not a symlink")
	}
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return lock, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("skill lock must be a regular file")
	}
	raw, err := os.ReadFile(path)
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
	return &saved, nil
}

func (l *skillLock) remember(scope, key string, entry skillLockEntry) error {
	if l.Scopes[scope][key] == entry {
		return nil
	}
	dir := filepath.Dir(l.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// 只在写锁文件的短窗口互斥。重读后合并其他进程已落盘的作用域，拒绝覆盖同一键的并发修改。
	guard := l.path + ".writing"
	if err := os.Mkdir(guard, 0700); err != nil {
		return fmt.Errorf("acquire Skill lock writer: %w", err)
	}
	defer func() { _ = os.Remove(guard) }()
	current, err := loadSkillLock(l.path)
	if err != nil {
		return err
	}
	if other := current.Scopes[scope][key]; other != l.Scopes[scope][key] && other != entry {
		return fmt.Errorf("skill lock mapping changed concurrently for %s", key)
	}
	if current.Scopes[scope] == nil {
		current.Scopes[scope] = make(map[string]skillLockEntry)
	}
	current.Scopes[scope][key] = entry
	// encoding/json 按字符串键排序。CreateTemp 在同目录创建 0600 文件，替换前关闭句柄。
	tmp, err := os.CreateTemp(dir, ".agent-skills-*")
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
	if err := config.ReplaceFile(tmp.Name(), l.path); err != nil {
		return err
	}
	l.Scopes = current.Scopes
	return nil
}
