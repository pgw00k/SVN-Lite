// 按变更清单分批下载和应用文件，并恢复被中断的批次。
package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

type stagedChange struct {
	Change
	Status string
}

// 路径索引使用 SQLite 默认 BINARY 顺序，'/' 的下一个字节是 '0'。
// 因此 [父路径+'/', 父路径+'0') 恰好是全部后代，可直接范围查找。
// 目录替换为同名文件时，最终父记录为 added/file，也要屏蔽原目录里的删除项。
const effectiveChangesFromSQL = ` FROM pending_changes c
WHERE c.download_status NOT IN ('COVERED','MERGED') AND NOT (c.kind='dir' AND c.item IN ('modified','none'))
AND c.path NOT IN (
 SELECT child.path FROM pending_changes parent CROSS JOIN pending_changes child
 WHERE parent.item IN ('added','replaced','deleted') AND parent.download_status<>'MERGED'
 AND child.path >= parent.path || '/' AND child.path < parent.path || '0'
)`

const effectiveChangesSQL = `SELECT COUNT(*)` + effectiveChangesFromSQL

func effectiveChangeCount(stage string) (int64, error) {
	l, err := openLocalDB(stage)
	if err != nil {
		return 0, err
	}
	defer l.close()
	var n int64
	err = l.db.QueryRow(effectiveChangesSQL).Scan(&n)
	return n, err
}

// 默认按页下载、应用并释放备份。下一页仅在当前批次安全提交后开始。
func syncChangesInBatches(ctx context.Context, root, repository string, revision int64, stage string, opts UpdateOptions, report *progressReporter) error {
	l, err := openLocalDB(stage)
	if err != nil {
		return err
	}
	defer l.close()
	var total int64
	if err := l.db.QueryRow(effectiveChangesSQL).Scan(&total); err != nil {
		return err
	}
	if total == 0 {
		return nil
	}
	backupRoot := filepath.Join(stage, "backup")
	// With no active transaction journal, leftovers here belong to batches
	// whose APPLIED state was already committed.
	if _, err := os.Stat(filepath.Join(root, transactionName)); os.IsNotExist(err) {
		if err := os.RemoveAll(backupRoot); err != nil {
			return err
		}
	}

	downloader := BatchDownloader{Repository: repository, Revision: revision, Stage: stage, Options: opts, Report: report}
	var applied int64
	if err := l.db.QueryRow(effectiveChangesSQL + ` AND c.download_status='APPLIED'`).Scan(&applied); err != nil {
		return err
	}
	report.log("apply plan: %d/%d already committed, batch limit %d", applied, total, opts.BatchSize)
	// 先处理无错误项，再集中补偿一次。两轮都按原始分页末尾推进，不在原地反复取失败项。
	for _, pass := range []BatchPass{MainPass, RetryPass} {
		if pass == RetryPass {
			if applied == total {
				break
			}
			if err := downloader.ResolveDirectoryAliases(ctx, l.db, true); err != nil {
				return err
			}
			if err := l.db.QueryRow(effectiveChangesSQL).Scan(&total); err != nil {
				return err
			}
			report.log("retrying %d deferred paths after the main pass", total-applied)
		}
		lastPath := ""
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			batch, err := downloader.Page(l.db, lastPath, pass)
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				break
			}
			lastPath = batch[len(batch)-1].Rel
			ready, err := downloader.Download(ctx, l.db, batch)
			if err != nil {
				return err
			}
			n, err := applyStagedBatch(root, stage, l.db, ready, report)
			if err != nil {
				return err
			}
			applied += int64(n)
			report.log("batch complete: %d applied, %d deferred; %d/%d committed", n, len(batch)-n, applied, total)
		}
	}
	// 只有 SQLite 确认全部有效路径已提交，调用方才可以推进全局版本和删除会话。
	var missing int64
	if err := l.db.QueryRow(effectiveChangesSQL + ` AND c.download_status<>'APPLIED'`).Scan(&missing); err != nil {
		return err
	}
	if missing != 0 {
		return fmt.Errorf(`%d of %d paths still unresolved after the final pass; revision unchanged. See svn-lite failures --target "%s", then rerun update`, missing, total, root)
	}
	// Mark directory property-only changes complete for session bookkeeping.
	if _, err := l.db.Exec(`UPDATE pending_changes SET download_status='APPLIED' WHERE kind='dir' AND item='modified'`); err != nil {
		return err
	}
	report.log("all update batches applied: %d effective paths", applied)
	return nil
}

func pathExists(path string) bool { _, err := os.Lstat(path); return err == nil }
func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func recoverSQLiteTransaction(root string, j transactionJournal, stage string) error {
	l, err := openLocalDB(stage)
	if err != nil {
		return err
	}
	rows, err := l.db.Query(`SELECT path,existed FROM txn_entries ORDER BY seq DESC`)
	if err != nil {
		l.close()
		return err
	}
	backupRoot := filepath.Join(stage, "backup")
	for rows.Next() {
		var rel string
		var existed int
		if err := rows.Scan(&rel, &existed); err != nil {
			rows.Close()
			l.close()
			return err
		}
		if err := validateRel(rel); err != nil {
			rows.Close()
			l.close()
			return err
		}
		dst := filepath.Join(root, filepath.FromSlash(rel))
		if err := ensureNoSymlinkParents(root, dst); err != nil {
			rows.Close()
			l.close()
			return err
		}
		backup := filepath.Join(backupRoot, filepath.FromSlash(rel))
		staged := filepath.Join(stage, "downloads", filepath.FromSlash(rel))
		if existed != 0 {
			if pathExists(backup) {
				if pathExists(dst) && !pathExists(staged) {
					if err := os.MkdirAll(filepath.Dir(staged), 0755); err != nil {
						rows.Close()
						l.close()
						return err
					}
					if err := os.Rename(dst, staged); err != nil {
						rows.Close()
						l.close()
						return err
					}
				} else if pathExists(dst) {
					if err := os.RemoveAll(dst); err != nil {
						rows.Close()
						l.close()
						return err
					}
				}
				if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
					rows.Close()
					l.close()
					return err
				}
				if err := os.Rename(backup, dst); err != nil {
					rows.Close()
					l.close()
					return err
				}
			}
		} else if pathExists(dst) {
			if !pathExists(staged) {
				if err := os.MkdirAll(filepath.Dir(staged), 0755); err != nil {
					rows.Close()
					l.close()
					return err
				}
				if err := os.Rename(dst, staged); err != nil {
					rows.Close()
					l.close()
					return err
				}
			} else if err := os.RemoveAll(dst); err != nil {
				rows.Close()
				l.close()
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		l.close()
		return err
	}
	rows.Close()
	if _, err := l.db.Exec(`UPDATE pending_changes SET download_status='STAGED' WHERE path IN (SELECT path FROM txn_entries)`); err != nil {
		l.close()
		return err
	}
	if _, err := l.db.Exec(`DELETE FROM txn_entries`); err != nil {
		l.close()
		return err
	}
	_, err = l.db.Exec(`UPDATE update_session SET phase='diff_complete',updated_at=? WHERE id=1`, time.Now().UTC().Format(time.RFC3339Nano))
	l.close()
	if err != nil {
		return err
	}
	oldManifest := filepath.Join(stage, "old-manifest.json")
	data, err := os.ReadFile(oldManifest)
	if err != nil {
		return fmt.Errorf("old manifest missing from interrupted transaction: %w", err)
	}
	tmp := filepath.Join(root, manifestName+".recover")
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	if err := replaceFile(tmp, filepath.Join(root, manifestName)); err != nil {
		return err
	}
	if old, err := loadManifest(root); err == nil {
		if err := markInventoryNone(root, old.Repository, old.Revision); err != nil {
			return err
		}
	}
	if err := clearJournal(root); err != nil {
		return err
	}
	// Keep staged downloads and the session database for the next invocation.
	return nil
}
