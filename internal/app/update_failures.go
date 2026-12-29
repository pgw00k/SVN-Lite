// 在会话库记录未完成的单路径操作，并支持更新运行中只读查询失败清单。
package app

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

type failureWriter interface {
	Exec(string, ...any) (sql.Result, error)
}

// 磁盘耗尽影响后续所有下载和事务，不能把它当作单个路径失效。
func isStorageFull(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ENOSPC) {
		return true
	}
	// Win32 ERROR_DISK_FULL 与 ERROR_HANDLE_DISK_FULL 的原始系统错误码。
	if runtime.GOOS == "windows" && (errors.Is(err, syscall.Errno(112)) || errors.Is(err, syscall.Errno(39))) {
		return true
	}
	// svn 子进程自行写文件时 Go 只能拿到退出码，检查标准错误中的 POSIX 和 Windows APR 错误码。
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		msg := err.Error()
		return strings.Contains(msg, "E000028:") || strings.Contains(msg, "E720112:") || strings.Contains(msg, "E720039:")
	}
	return false
}

func recordFailure(db failureWriter, rel, status, step string, cause error) error {
	if isStorageFull(cause) {
		return cause
	}
	message := fmt.Sprintf("%s: %v", step, cause)
	result, err := db.Exec(`UPDATE pending_changes SET download_status=?,last_error=? WHERE path=?`, status, message, rel)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return fmt.Errorf("cannot record failure for %s", rel)
	}
	fmt.Fprintf(os.Stderr, "svn-lite: deferred %s (%s)\n", rel, message)
	return nil
}

// 只读连接不创建缺失的会话库，也不和正在更新的进程抢占目录锁。
func openFailureView(dir string) (*sql.DB, error) {
	path := filepath.ToSlash(filepath.Join(dir, databaseName))
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	location := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	return sql.Open("sqlite", location.String())
}

func Failures(target string, out io.Writer) error {
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	main, err := openFailureView(root)
	if err != nil {
		return err
	}
	defer main.Close()
	var stage string
	err = main.QueryRow(`SELECT value FROM metadata WHERE key='active_session_stage'`).Scan(&stage)
	if err == sql.ErrNoRows {
		_, err = fmt.Fprintln(out, "No active update session.")
		return err
	}
	if err != nil {
		return err
	}
	if filepath.Base(stage) != stage || !strings.HasPrefix(stage, ".svn-lite-tmp-") {
		return fmt.Errorf("invalid update stage %q", stage)
	}
	db, err := openFailureView(filepath.Join(root, stage))
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT c.path,c.download_status,c.last_error` + effectiveChangesFromSQL +
		` AND c.download_status<>'APPLIED' AND c.last_error<>'' ORDER BY c.path`)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var rel, status, message string
		if err := rows.Scan(&rel, &status, &message); err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "%s\t%s\t%s\n", status, rel, message); err != nil {
			return err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%d unresolved paths in %s\n", count, stage)
	return err
}
