// Windows 由内核在最后一个句柄关闭时移除锁文件，强制终止进程后也能恢复会话。
package app

import (
	"os"

	"golang.org/x/sys/windows"
)

func createLockFile(path string) (*os.File, func(), error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, nil, err
	}
	// CREATE_NEW 同时兼容旧版的互斥规则，不能根据可能复用的 PID 自动删除已有锁。
	handle, err := windows.CreateFile(name, windows.GENERIC_WRITE|windows.DELETE,
		windows.FILE_SHARE_READ, nil, windows.CREATE_NEW, windows.FILE_FLAG_DELETE_ON_CLOSE, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "create lock", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(handle), path)
	return file, func() { _ = file.Close() }, nil
}
