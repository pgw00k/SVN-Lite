// 记录批次回滚意图。单个文件安装失败时先恢复其旧文件，再提交同批的其他成功项。
package app

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type preparedChange struct {
	Change
	Destination string
	Backup      string
	Source      string
	Existed     bool
	Failure     error
}

// 暂存源丢失时重新下载；文件被占用时保留已下载的内容。
func (op preparedChange) RecordFailure(tx *sql.Tx, step string, err error) error {
	status := "STAGED"
	if op.Item != "deleted" && !pathExists(op.Source) {
		status = "PENDING"
	}
	return recordFailure(tx, op.Rel, status, step, err)
}

func prepareEntry(root, stage string, ch Change) (preparedChange, error) {
	rel := filepath.FromSlash(ch.Rel)
	op := preparedChange{
		Change:      ch,
		Destination: filepath.Join(root, rel),
		Backup:      filepath.Join(stage, "backup", rel),
		Source:      filepath.Join(stage, "downloads", rel),
	}
	if err := ensureNoSymlinkParents(root, op.Destination); err != nil {
		return op, err
	}
	_, err := os.Lstat(op.Destination)
	if err != nil && !os.IsNotExist(err) {
		return op, err
	}
	op.Existed = err == nil
	if ch.Item != "deleted" {
		// 源文件消失时，原文件必须留在原位，补偿轮会按需重新下载。
		if err := ensureNoSymlinkParents(stage, op.Source); err != nil {
			return op, err
		}
		info, err := os.Lstat(op.Source)
		if err != nil {
			return op, err
		}
		if info.IsDir() != (ch.Kind == "dir") {
			return op, fmt.Errorf("unexpected staged node kind for %s", ch.Rel)
		}
	}
	return op, nil
}

// 只有旧内容尚未移动或已恢复到原位，才允许将失败留到最后处理。
// 恢复失败保留活动事务日志，由外层执行整批恢复，禁止清理备份。
func (op *preparedChange) Install() error {
	if op.Existed {
		if err := os.MkdirAll(filepath.Dir(op.Backup), 0755); err != nil {
			return err
		}
		if err := os.Rename(op.Destination, op.Backup); err != nil {
			return err
		}
	}
	if op.Item == "deleted" {
		return nil
	}
	err := os.MkdirAll(filepath.Dir(op.Destination), 0755)
	if err == nil {
		err = os.Rename(op.Source, op.Destination)
	}
	if err != nil && op.Existed {
		if restoreErr := os.Rename(op.Backup, op.Destination); restoreErr != nil {
			return &restoreFailure{fmt.Errorf("install %s: %v; restore backup: %w", op.Rel, err, restoreErr)}
		}
	}
	return err
}

type restoreFailure struct{ error }

func applyStagedBatch(root, stage string, db *sql.DB, batch []stagedChange, report *progressReporter) (int, error) {
	if len(batch) == 0 {
		return 0, nil
	}
	backupRoot := filepath.Join(stage, "backup")
	if err := os.RemoveAll(backupRoot); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(backupRoot, 0755); err != nil {
		return 0, err
	}

	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM txn_entries`); err != nil {
		return 0, err
	}
	ops := make([]preparedChange, 0, len(batch))
	for _, entry := range batch {
		if err := validateRel(entry.Rel); err != nil {
			return 0, err
		}
		op, err := prepareEntry(root, stage, entry.Change)
		if err != nil {
			if err := op.RecordFailure(tx, "preflight", err); err != nil {
				return 0, err
			}
			continue
		}
		if _, err := tx.Exec(`INSERT INTO txn_entries(path,existed) VALUES(?,?)`, entry.Rel, boolInt(op.Existed)); err != nil {
			return 0, err
		}
		ops = append(ops, op)
	}
	if len(ops) == 0 {
		return 0, tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE update_session SET phase='applying',updated_at=? WHERE id=1`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if err := writeJournal(root, transactionJournal{Version: 2, Stage: filepath.Base(stage)}); err != nil {
		return 0, err
	}

	report.log("applying batch of %d paths", len(ops))
	for i := range ops {
		op := &ops[i]
		op.Failure = op.Install()
		var fatal *restoreFailure
		if errors.As(op.Failure, &fatal) || isStorageFull(op.Failure) {
			return 0, op.Failure
		}
		if report.enabled && (i+1)%100 == 0 {
			report.log("batch apply progress: %d/%d", i+1, len(ops))
		}
	}

	// 已安装与失败项在同一事务中落库，不能将整批笼统标为 APPLIED。
	commit, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer commit.Rollback()
	applied := 0
	for _, op := range ops {
		if op.Failure != nil {
			if err := op.RecordFailure(commit, "apply", op.Failure); err != nil {
				return 0, err
			}
			continue
		}
		if _, err := commit.Exec(`UPDATE pending_changes SET download_status='APPLIED',last_error='' WHERE path=?`, op.Rel); err != nil {
			return 0, err
		}
		applied++
	}
	if _, err := commit.Exec(`UPDATE update_session SET phase='diff_complete',updated_at=? WHERE id=1`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return 0, err
	}
	if err := commit.Commit(); err != nil {
		return 0, err
	}
	if err := clearJournal(root); err != nil {
		return 0, err
	}
	if _, err := db.Exec(`DELETE FROM txn_entries`); err != nil {
		return 0, err
	}
	return applied, os.RemoveAll(backupRoot)
}
