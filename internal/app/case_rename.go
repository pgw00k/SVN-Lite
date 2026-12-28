// 在完整清单中合并 Windows 同一路径的大小写改名，保留原始 Diff 供断点核对。
package app

import (
	"os"
	"path/filepath"
)

// SQLite NOCASE 只筛选 ASCII 大小写候选，实际覆盖关系要在本机再次确认。
// 只检查候选路径，无需遍历镜像。旧目录的后代仍由原始删除记录屏蔽。
func (s DiffStore) MarkCaseRenames(root string) error {
	rows, err := s.DB.Query(`SELECT d.path,a.path FROM pending_changes d
		JOIN pending_changes a ON a.path=d.path COLLATE NOCASE
		WHERE d.item='deleted' AND d.download_status IN ('PENDING','STAGED')
		AND a.item IN ('added','replaced')`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var covered []string
	for rows.Next() {
		var oldPath, newPath string
		if err := rows.Scan(&oldPath, &newPath); err != nil {
			return err
		}
		same, err := sameLocalTarget(root, oldPath, newPath)
		if err != nil {
			return err
		}
		if same {
			covered = append(covered, oldPath)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(covered) == 0 {
		return nil
	}
	// 先关闭游标再使用单连接开启事务，新增记录将通过同卷重命名安装目标拼写。
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, path := range covered {
		if _, err := tx.Exec(`UPDATE pending_changes SET download_status='COVERED',last_error='' WHERE path=?`, path); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func sameLocalTarget(root, oldPath, newPath string) (bool, error) {
	for _, rel := range []string{oldPath, newPath} {
		if err := validateRel(rel); err != nil {
			return false, err
		}
	}
	oldInfo, err := os.Lstat(filepath.Join(root, filepath.FromSlash(oldPath)))
	if os.IsNotExist(err) {
		return true, nil
	} // 旧路径已不存在，不能在安装新文件后再删除它。
	if err != nil {
		return false, err
	}
	newInfo, err := os.Lstat(filepath.Join(root, filepath.FromSlash(newPath)))
	if os.IsNotExist(err) {
		return false, nil
	} // 大小写敏感的目录仍然执行两项操作。
	if err != nil {
		return false, err
	}
	return os.SameFile(oldInfo, newInfo), nil
}
