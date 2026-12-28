// 验证 Windows 子进程绕过正常清理逻辑退出后，互斥锁自动释放且旧锁仍受保护。
package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestWindowsLockAfterProcessExit(t *testing.T) {
	const key = "SVN_LITE_TEST_EXIT_LOCK"
	if root := os.Getenv(key); root != "" {
		if _, err := acquireLock(root); err != nil {
			t.Fatal(err)
		}
		// 跳过 defer 和 unlock，模拟异常退出。
		os.Exit(0)
	}
	root := filepath.Join(t.TempDir(), "mirror")
	child := exec.Command(os.Args[0], "-test.run=^TestWindowsLockAfterProcessExit$")
	child.Env = append(os.Environ(), key+"="+root)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("child: %v: %s", err, out)
	}
	unlock, err := acquireLock(root)
	if err != nil {
		t.Fatal(err)
	}
	if release, err := acquireLock(root); err == nil {
		release()
		t.Error("lock was not exclusive")
	}
	unlock()
	path := root + ".svn-lite.lock"
	if err := os.WriteFile(path, []byte("pid=123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if release, err := acquireLock(root); err == nil {
		release()
		t.Fatal("overwrote a legacy lock")
	}
}
