// 在目标目录旁持有独占锁，保证同一时刻只有一个进程能修改镜像和断点。
package app

import (
	"fmt"
	"os"
)

func acquireLock(root string) (func(), error) {
	path := root + ".svn-lite.lock"
	f, unlock, err := createLockFile(path)
	if err != nil {
		if os.IsExist(err) || pathExists(path) {
			return nil, fmt.Errorf("checkout is locked (%s); ensure no svn-lite process is running, then remove the stale lock if necessary", path)
		}
		return nil, err
	}
	if _, err := fmt.Fprintf(f, "pid=%d\n", os.Getpid()); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}
