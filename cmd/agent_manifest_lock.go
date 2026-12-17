// Skill 的逻辑键只在同一后端、租户和实际 Beta 应用内有效。锁中不保存凭据、清单正文或服务端回执。
// 每个待管理键在批次开始时保留独立不可变比较基准；写入全程锚定在无符号链接父目录 *os.Root 句柄，
// 通过独立常规伴随文件的内核文件锁（Unix flock / Windows LockFileEx）序列化，进程异常退出由内核自动释放。
package cmd

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/qfeius/makecli/internal/api"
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
	root, base, _, err := openNoSymlinkParent(path, false)
	if errors.Is(err, os.ErrNotExist) {
		return &skillLock{
			path:     path,
			Version:  1,
			Scopes:   make(map[string]map[string]skillLockEntry),
			baseline: make(map[string]map[string]skillLockEntry),
		}, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return loadSkillLockFromRoot(root, base, path)
}

func loadSkillLockFromRoot(root *os.Root, base, displayPath string) (*skillLock, error) {
	lock := &skillLock{
		path:     displayPath,
		Version:  1,
		Scopes:   make(map[string]map[string]skillLockEntry),
		baseline: make(map[string]map[string]skillLockEntry),
	}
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
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("skill lock %s must be valid UTF-8", displayPath)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var saved skillLock
	if dec.Decode(&saved) != nil || dec.Decode(new(any)) != io.EOF || saved.Version != 1 || saved.Scopes == nil {
		return nil, fmt.Errorf("invalid Skill lock %s", displayPath)
	}
	for scope, entries := range saved.Scopes {
		if scope == "" || entries == nil {
			return nil, fmt.Errorf("invalid Skill lock scope in %s", displayPath)
		}
		for key, entry := range entries {
			if key == "" || !validPluginKey(entry.PluginKey) || entry.Version < 1 || !digestPattern.MatchString(entry.ManifestDigest) {
				return nil, fmt.Errorf("invalid Skill lock entry in %s", displayPath)
			}
		}
	}
	saved.path = displayPath
	saved.baseline = cloneLockScopes(saved.Scopes)
	return &saved, nil
}

// checkUnchanged 在发起远端发布或 Agent 绑定/解绑前对比当前磁盘锁与本批次初始快照，避免基于陈旧映射继续操作。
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
	parentRoot, baseName, _, err := openNoSymlinkParent(l.path, true)
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()

	lockFileName := baseName + ".lock"
	lockFile, err := openLockGuardFile(parentRoot, lockFileName, baseName)
	if err != nil {
		return fmt.Errorf("open Skill lock guard: %w", err)
	}
	defer func() { _ = lockFile.Close() }()

	unlock, err := lockSkillFile(lockFile, skillLockWaitTimeout)
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()
	if err := verifyLockGuardIdentity(parentRoot, lockFile, lockFileName, baseName); err != nil {
		return fmt.Errorf("verify Skill lock guard: %w", err)
	}

	current, err := loadSkillLockFromRoot(parentRoot, baseName, l.path)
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

	// 先在内存序列化并校验与读取一致的字节上限，避免写入后导致下一次无法读取。
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(current); err != nil {
		return err
	}
	if buf.Len() > maxSkillLockBytes {
		return fmt.Errorf("skill lock exceeds %d bytes limit (%d bytes); existing lock preserved", maxSkillLockBytes, buf.Len())
	}

	tmpName := ".agent-skills-" + rand.Text()
	tmp, err := parentRoot.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	// 先记录已创建句柄的对象身份（若 Stat 失败则不按名称盲删，直接关闭并返回错误）。
	tmpInfo, statErr := tmp.Stat()
	if statErr != nil {
		_ = tmp.Close()
		return statErr
	}
	removeTmp := true
	defer func() {
		if !removeTmp {
			return
		}
		if cur, err := parentRoot.Lstat(tmpName); err == nil && os.SameFile(tmpInfo, cur) {
			_ = parentRoot.Remove(tmpName)
		}
	}()
	payload := buf.Bytes()
	_, writeErr := tmp.Write(payload)
	if writeErr == nil {
		if afterInfo, aErr := tmp.Stat(); aErr == nil {
			tmpInfo = afterInfo
		} else {
			writeErr = aErr
		}
	}
	closeErr := tmp.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := replaceLockFileInRoot(parentRoot, tmpName, baseName, tmpInfo, payload); err != nil {
		return err
	}
	removeTmp = false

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

// afterLockCommitRead 仅用于包内测试在提交后正式目标回读完成后、目录项复核前注入并发替换。
var afterLockCommitRead func()

// replaceLockFileInRoot 锚定在 parentRoot 上，在每次原子替换尝试前后均校验对象身份与落盘内容一致性，
// 防止同目录并发写入方在回读前后替换文件或原地篡改内容；Windows 上若短暂命中共享冲突做有界重试。
func replaceLockFileInRoot(parentRoot *os.Root, tmpName, targetName string, expectedTmpInfo os.FileInfo, expectedContent []byte) error {
	return replaceLockFileInRootWithHooks(parentRoot, tmpName, targetName, expectedTmpInfo, expectedContent, nil, afterLockCommitRead)
}

func replaceLockFileInRootWithHook(parentRoot *os.Root, tmpName, targetName string, expectedTmpInfo os.FileInfo, expectedContent []byte, afterRead func()) error {
	return replaceLockFileInRootWithHooks(parentRoot, tmpName, targetName, expectedTmpInfo, expectedContent, afterRead, nil)
}

func replaceLockFileInRootWithHooks(parentRoot *os.Root, tmpName, targetName string, expectedTmpInfo os.FileInfo, expectedContent []byte, afterRead, afterCommitRead func()) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 10
	}
	var err error
	for i := range attempts {
		if i > 0 {
			time.Sleep(15 * time.Millisecond)
		}
		err = commitLockTempFileAttempt(parentRoot, tmpName, targetName, expectedTmpInfo, expectedContent, afterRead)
		if err == nil {
			return verifyCommittedLockFileWithHook(parentRoot, targetName, expectedTmpInfo, expectedContent, afterCommitRead)
		}
		if errors.Is(err, errLockTempTampered) {
			return err
		}
	}
	return err
}

var errLockTempTampered = errors.New("skill lock staging file tampered")

func commitLockTempFileAttempt(parentRoot *os.Root, tmpName, targetName string, expectedTmpInfo os.FileInfo, expectedContent []byte, afterRead func()) error {
	curTmp, lErr := parentRoot.Lstat(tmpName)
	if lErr != nil || !curTmp.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, curTmp) {
		return fmt.Errorf("%w: %q identity changed before commit", errLockTempTampered, tmpName)
	}
	f, err := parentRoot.Open(tmpName)
	if err != nil {
		return err
	}
	fdInfo, sErr := f.Stat()
	if sErr != nil || !fdInfo.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, fdInfo) {
		_ = f.Close()
		return fmt.Errorf("%w: %q identity changed before commit", errLockTempTampered, tmpName)
	}
	actual, rErr := io.ReadAll(io.LimitReader(f, maxSkillLockBytes+1))
	if rErr != nil {
		_ = f.Close()
		return rErr
	}
	if !bytes.Equal(actual, expectedContent) {
		_ = f.Close()
		return fmt.Errorf("%w: %q content modified before commit", errLockTempTampered, tmpName)
	}
	if afterRead != nil {
		afterRead()
	}
	// Unix 上保留已验证句柄直至重命名完成，并在 Rename 前再次确认目录项仍指向同一对象；
	// Windows 上需先关闭句柄避免共享冲突，随后立即复核目录项身份再 Rename。
	if runtime.GOOS == "windows" {
		if cErr := f.Close(); cErr != nil {
			return cErr
		}
		postTmp, pErr := parentRoot.Lstat(tmpName)
		if pErr != nil || !postTmp.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, postTmp) {
			return fmt.Errorf("%w: %q directory entry replaced after read", errLockTempTampered, tmpName)
		}
		return parentRoot.Rename(tmpName, targetName)
	}
	defer func() { _ = f.Close() }()
	postTmp, pErr := parentRoot.Lstat(tmpName)
	if pErr != nil || !postTmp.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, postTmp) {
		return fmt.Errorf("%w: %q directory entry replaced after read", errLockTempTampered, tmpName)
	}
	return parentRoot.Rename(tmpName, targetName)
}

func verifyCommittedLockFileWithHook(parentRoot *os.Root, targetName string, expectedTmpInfo os.FileInfo, expectedContent []byte, afterCommitRead func()) error {
	expectedSize := int64(len(expectedContent))
	st, err := parentRoot.Lstat(targetName)
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, st) || st.Size() != expectedSize {
		return fmt.Errorf("skill lock %q identity verification failed after commit", targetName)
	}
	f, err := parentRoot.Open(targetName)
	if err != nil {
		return err
	}
	fdInfo, sErr := f.Stat()
	if sErr != nil || !fdInfo.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, fdInfo) || fdInfo.Size() != expectedSize {
		_ = f.Close()
		return fmt.Errorf("skill lock %q opened handle identity verification failed after commit", targetName)
	}
	actual, rErr := io.ReadAll(io.LimitReader(f, maxSkillLockBytes+1))
	if rErr != nil {
		_ = f.Close()
		return rErr
	}
	if !bytes.Equal(actual, expectedContent) {
		_ = f.Close()
		return fmt.Errorf("skill lock %q content verification failed after commit", targetName)
	}
	if afterCommitRead != nil {
		afterCommitRead()
	}
	if runtime.GOOS == "windows" {
		if cErr := f.Close(); cErr != nil {
			return cErr
		}
		postSt, pErr := parentRoot.Lstat(targetName)
		if pErr != nil || !postSt.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, postSt) ||
			postSt.Size() != expectedSize || !postSt.ModTime().Equal(fdInfo.ModTime()) {
			return fmt.Errorf("skill lock %q modified or replaced during post-commit verification", targetName)
		}
		rf, oErr := parentRoot.Open(targetName)
		if oErr != nil {
			return oErr
		}
		rfInfo, rsErr := rf.Stat()
		if rsErr != nil || !rfInfo.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, rfInfo) ||
			rfInfo.Size() != expectedSize || !rfInfo.ModTime().Equal(fdInfo.ModTime()) {
			_ = rf.Close()
			return fmt.Errorf("skill lock %q modified or replaced during post-commit verification", targetName)
		}
		recheck, rrErr := io.ReadAll(io.LimitReader(rf, maxSkillLockBytes+1))
		rcErr := rf.Close()
		if rrErr != nil {
			return rrErr
		}
		if rcErr != nil {
			return rcErr
		}
		if !bytes.Equal(recheck, expectedContent) {
			return fmt.Errorf("skill lock %q content modified during post-commit verification", targetName)
		}
		finalSt, finalErr := parentRoot.Lstat(targetName)
		if finalErr != nil || !finalSt.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, finalSt) ||
			finalSt.Size() != expectedSize || !finalSt.ModTime().Equal(fdInfo.ModTime()) {
			return fmt.Errorf("skill lock %q modified or replaced during post-commit verification", targetName)
		}
		return nil
	}
	// Unix 上保持已验证句柄直至完成最终目录项与句柄元数据及二次回读复核，
	// 防止读取窗口内目录项替换、同 inode 原地截断或同长度同时间片原地覆写。
	postSt, pErr := parentRoot.Lstat(targetName)
	postFd, fErr := f.Stat()
	if pErr != nil || !postSt.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, postSt) ||
		postSt.Size() != expectedSize || !postSt.ModTime().Equal(fdInfo.ModTime()) {
		_ = f.Close()
		return fmt.Errorf("skill lock %q modified or replaced during post-commit verification", targetName)
	}
	if fErr != nil || !postFd.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, postFd) ||
		postFd.Size() != expectedSize || !postFd.ModTime().Equal(fdInfo.ModTime()) {
		_ = f.Close()
		return fmt.Errorf("skill lock %q modified or replaced during post-commit verification", targetName)
	}
	if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
		_ = f.Close()
		return seekErr
	}
	recheck, rrErr := io.ReadAll(io.LimitReader(f, maxSkillLockBytes+1))
	finalSt, finalErr := parentRoot.Lstat(targetName)
	cErr := f.Close()
	if rrErr != nil {
		return rrErr
	}
	if !bytes.Equal(recheck, expectedContent) {
		return fmt.Errorf("skill lock %q content modified during post-commit verification", targetName)
	}
	if finalErr != nil || !finalSt.Mode().IsRegular() || !os.SameFile(expectedTmpInfo, finalSt) ||
		finalSt.Size() != expectedSize || !finalSt.ModTime().Equal(fdInfo.ModTime()) {
		return fmt.Errorf("skill lock %q modified or replaced during post-commit verification", targetName)
	}
	if cErr != nil {
		return cErr
	}
	return nil
}

// openLockGuardFile 确保伴随锁是独立常规文件（禁止符号链接，且不得通过符号链接或硬链接别名为数据文件）。
// 在部分系统（如 macOS APFS）并发执行 openat(O_CREAT|O_NOFOLLOW) 首次创建时可能短暂返回 ENOENT，做有限重试。
func openLockGuardFile(parentRoot *os.Root, lockName, dataName string) (*os.File, error) {
	if st, err := parentRoot.Lstat(lockName); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("skill lock guard %q must be a regular file, not a symlink", lockName)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	var f *os.File
	var err error
	for range 5 {
		f, err = parentRoot.OpenFile(lockName, os.O_CREATE|os.O_RDWR, 0600)
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err != nil {
		return nil, err
	}

	if err := verifyLockGuardIdentity(parentRoot, f, lockName, dataName); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func verifyLockGuardIdentity(parentRoot *os.Root, f *os.File, lockName, dataName string) error {
	fdInfo, statErr := f.Stat()
	pathInfo, lstatErr := parentRoot.Lstat(lockName)
	if statErr != nil || lstatErr != nil || !fdInfo.Mode().IsRegular() || !pathInfo.Mode().IsRegular() || !os.SameFile(fdInfo, pathInfo) {
		return fmt.Errorf("skill lock guard %q identity verification failed", lockName)
	}
	if dataInfo, dErr := parentRoot.Lstat(dataName); dErr == nil && os.SameFile(fdInfo, dataInfo) {
		return fmt.Errorf("skill lock guard %q must not alias lock data file %q", lockName, dataName)
	}
	return nil
}
