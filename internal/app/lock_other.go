//go:build !windows

// 非 Windows 平台保留独占创建和退出时移除锁文件的行为。
package app

import "os"

func createLockFile(path string) (*os.File, func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, nil, err
	}
	return file, func() {
		_ = file.Close()
		_ = os.Remove(path)
	}, nil
}
