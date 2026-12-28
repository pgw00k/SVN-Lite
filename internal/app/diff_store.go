// 将已解析的路径及未完成的目录任务保存在会话库中，确保重启后可以继续生成清单。
package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// 每批最多缓存与旧版一个检查点相同的路径数，不在网络等待期间持有写路径的事务。
const diffCommitEvery = 250

type DiffJob struct {
	Path    string // 空字符串表示仓库根目录
	Shallow bool
}

type DiffStore struct {
	DB *sql.DB
}

func (s DiffStore) Initialize(repository string, from, to int64) (bool, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var repo, phase string
	var base, target int64
	err = tx.QueryRow(`SELECT repository,from_revision,to_revision,phase FROM update_session WHERE id=1`).
		Scan(&repo, &base, &target, &phase)
	fresh := errors.Is(err, sql.ErrNoRows)
	switch {
	case fresh:
		if _, err := tx.Exec(`DELETE FROM pending_changes; DELETE FROM txn_entries;`); err != nil {
			return false, err
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := tx.Exec(`INSERT INTO update_session(id,repository,from_revision,to_revision,phase,raw_paths,created_at,updated_at)
			VALUES(1,?,?,?,'diff_incomplete',0,?,?)`, repository, from, to, now, now); err != nil {
			return false, err
		}
	case err != nil:
		return false, err
	case repo != repository || base != from || target != to:
		return false, fmt.Errorf("unfinished update session is for %s r%d:r%d, requested %s r%d:r%d", repo, base, target, repository, from, to)
	case phase == "diff_complete" || phase == "applying":
		// 应用阶段之前清单已完整，不能重放 Diff 覆盖已提交批次的状态。
		return true, nil
	case phase != "diff_incomplete":
		return false, fmt.Errorf("unknown update session phase %q", phase)
	}

	// 仅在临时会话库建表。旧库只有部分路径，没有可靠的目录完成标记，从根的浅层任务接管。
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS diff_jobs (
		path TEXT PRIMARY KEY, shallow INTEGER NOT NULL
	)`); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO diff_jobs(path,shallow)
		SELECT '',? WHERE NOT EXISTS (SELECT 1 FROM diff_jobs)`, !fresh); err != nil {
		return false, err
	}
	return false, tx.Commit()
}

func (s DiffStore) Next() (DiffJob, error) {
	var job DiffJob
	err := s.DB.QueryRow(`SELECT path,shallow FROM diff_jobs ORDER BY path LIMIT 1`).Scan(&job.Path, &job.Shallow)
	if err == nil && job.Path != "" {
		err = validateRel(job.Path)
	}
	return job, err
}

func (s DiffStore) Split(job DiffJob) error {
	_, err := s.DB.Exec(`UPDATE diff_jobs SET shallow=1 WHERE path=?`, job.Path)
	return err
}

func (s DiffStore) Count() (int64, error) {
	var count int64
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM pending_changes`).Scan(&count)
	return count, err
}

// 同一版本对的重放只覆盖变更类型不同的记录，保留已下载文件的状态。
const upsertChangeSQL = `INSERT INTO pending_changes(path,item,kind,download_status,last_error)
	VALUES(?,?,?,'PENDING','')
	ON CONFLICT(path) DO UPDATE SET item=excluded.item,kind=excluded.kind,download_status='PENDING',last_error=''
	WHERE pending_changes.item<>excluded.item OR pending_changes.kind<>excluded.kind`

func (s DiffStore) Save(job DiffJob, changes []Change) (int64, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(upsertChangeSQL)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	for _, ch := range changes {
		if _, err := stmt.Exec(ch.Rel, ch.Item, ch.Kind); err != nil {
			return 0, fmt.Errorf("store changed path %s: %w", ch.Rel, err)
		}
	}
	// 进程被强制关闭时无法进入失败处理。首个完整检查点同时保存下次启动的拆分策略。
	// 本次递归若正常结束，Complete 直接移除任务，无需再次访问子目录。
	if !job.Shallow && len(changes) >= diffCommitEvery {
		if _, err := tx.Exec(`UPDATE diff_jobs SET shallow=1 WHERE path=? AND shallow=0`, job.Path); err != nil {
			return 0, err
		}
	}
	// 会话库只有一个连接，事务期间的统计也必须通过 tx 执行。
	var count int64
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pending_changes`).Scan(&count); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE update_session SET raw_paths=?,updated_at=? WHERE id=1`,
		count, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return 0, err
	}
	return count, tx.Commit()
}

// 父目录出队、子目录入队和最终完成标记原子提交。list 截断或退出异常时整次展开回滚。
func (s DiffStore) Complete(ctx context.Context, job DiffJob, source DiffSource) (int64, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if job.Shallow {
		// 新增或替换目录由后续目录导出覆盖，且可能在起始版本中不存在。
		stmt, err := tx.Prepare(`INSERT INTO diff_jobs(path,shallow)
			SELECT ?,0 WHERE NOT EXISTS (SELECT 1 FROM pending_changes
			WHERE path=? AND kind='dir' AND item IN ('added','replaced','deleted'))`)
		if err != nil {
			return 0, err
		}
		defer stmt.Close()
		if err := source.Directories(ctx, job, func(path string) error {
			_, err := stmt.Exec(path, path)
			return err
		}); err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM diff_jobs WHERE path=?`, job.Path); err != nil {
		return 0, err
	}
	var remaining int64
	if err := tx.QueryRow(`SELECT COUNT(*) FROM diff_jobs`).Scan(&remaining); err != nil {
		return 0, err
	}
	if remaining == 0 {
		if _, err := tx.Exec(`UPDATE update_session SET phase='diff_complete',
			raw_paths=(SELECT COUNT(*) FROM pending_changes),updated_at=? WHERE id=1`,
			time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return 0, err
		}
	}
	return remaining, tx.Commit()
}
