/**
 * [INPUT]: 依赖 fmt、os、path/filepath、strings、testing；注入包级 renameFile 钩子
 * [OUTPUT]: 验证 installBinary 原子安装、stage 清理、回滚成功、回滚失败恢复提示
 * [POS]: internal/update 安装测试，使用临时安装目录，覆盖同目录并发与 Windows 回滚
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package update

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeExec 写一个可执行文件
func writeExec(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0755); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// stubRename 安装一个 renameFile 桩：failCalls 中列出的调用序号返回错误，其余委托
// 真实 os.Rename（保证文件系统状态一致）。返回还原函数。
// 调用序：1=备份(exe→.old) 2=安装(stage→exe) 3=回滚(.old→exe)。
func stubRename(failCalls ...int) func() {
	orig := renameFile
	shouldFail := map[int]bool{}
	for _, c := range failCalls {
		shouldFail[c] = true
	}
	calls := 0
	renameFile = func(oldPath, newPath string) error {
		calls++
		if shouldFail[calls] {
			return fmt.Errorf("simulated rename failure on call %d", calls)
		}
		return os.Rename(oldPath, newPath)
	}
	return func() { renameFile = orig }
}

func TestInstallBinaryReplaces(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "makecli")
	writeExec(t, exe, "OLD")
	// 其他进程或上次遗留的暂存文件必须保持原样。
	stage := filepath.Join(dir, ".makecli.tmp")
	writeExec(t, stage, "OTHER")
	archive := writeTempFile(t, makeArchive(t, []byte("NEW")))

	if err := installBinary(archive, "release.tar.gz", exe); err != nil {
		t.Fatalf("installBinary: %v", err)
	}
	if got, err := os.ReadFile(exe); err != nil || string(got) != "NEW" {
		t.Errorf("installed binary = %q, %v", got, err)
	}
	if got, err := os.ReadFile(stage); err != nil || string(got) != "OTHER" {
		t.Errorf("other process's stage = %q, %v", got, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Errorf("unexpected files after install: %v, %v", entries, err)
	}
}

// Unix 只用一次 rename 发布，Windows 首次 rename 备份；失败时两者均应保留旧程序。
func TestInstallBinaryFailedRenameKeepsOriginal(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "makecli")
	writeExec(t, exe, "OLD")
	archive := writeTempFile(t, makeArchive(t, []byte("NEW")))
	orig := renameFile
	t.Cleanup(func() { renameFile = orig })
	renameFile = func(src, dst string) error {
		if runtime.GOOS != "windows" && (dst != exe || filepath.Dir(src) != dir) {
			t.Errorf("expected direct rename over %s, got %s -> %s", exe, src, dst)
		}
		return fmt.Errorf("simulated rename failure")
	}

	if err := installBinary(archive, "release.tar.gz", exe); err == nil {
		t.Fatal("expected rename failure")
	}
	if got, err := os.ReadFile(exe); err != nil || string(got) != "OLD" {
		t.Errorf("original binary = %q, %v", got, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("unexpected files after failure: %v, %v", entries, err)
	}
}

// TestInstallWithBackupRollsBackOnInstallFailure 验证安装(步骤3)失败、回滚成功时恢复原二进制
func TestInstallWithBackupRollsBackOnInstallFailure(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "makecli")
	writeExec(t, exe, "OLD")
	newBin := filepath.Join(dir, "new")
	writeExec(t, newBin, "NEW")

	restore := stubRename(2) // 仅第 2 次(安装)失败，第 3 次(回滚)成功
	defer restore()

	err := installWithBackup(newBin, exe)
	if err == nil {
		t.Fatal("expected install failure, got nil")
	}
	if !strings.Contains(err.Error(), "rolled back") {
		t.Errorf("error = %q, want mention of rolled back", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "OLD" {
		t.Errorf("exe content = %q, want OLD (rolled back)", got)
	}
}

// TestInstallWithBackupRecoveryMessageWhenRollbackFails 验证回滚也失败时给出手动恢复提示，且备份保留
func TestInstallWithBackupRecoveryMessageWhenRollbackFails(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "makecli")
	writeExec(t, exe, "OLD")
	newBin := filepath.Join(dir, "new")
	writeExec(t, newBin, "NEW")

	restore := stubRename(2, 3) // 安装与回滚都失败
	defer restore()

	err := installWithBackup(newBin, exe)
	if err == nil {
		t.Fatal("expected install+rollback failure, got nil")
	}
	backupPath := exe + ".old"
	if !strings.Contains(err.Error(), backupPath) {
		t.Errorf("error = %q, want backup path %q for recovery", err, backupPath)
	}
	if !strings.Contains(err.Error(), "mv") {
		t.Errorf("error = %q, want manual recovery hint 'mv'", err)
	}
	got, statErr := os.ReadFile(backupPath)
	if statErr != nil {
		t.Fatalf("backup must be preserved on rollback failure: %v", statErr)
	}
	if string(got) != "OLD" {
		t.Errorf("backup content = %q, want OLD", got)
	}
}
