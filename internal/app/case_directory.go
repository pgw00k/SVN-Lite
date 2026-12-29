// Windows 上不同大小写的 SVN 目录会落到同一个物理目录。只展开有冲突的新增目录，禁止整目录移走原有文件。
package app

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type directoryCandidate struct {
	stagedChange
	Multiple bool
}

// 两种拼写同时新增时还没有本地目录，必须在向同一个暂存路径导出之前拦截。
const directoryAliasesSQL = `SELECT c.path,c.download_status,c.path COLLATE NOCASE IN (
 SELECT path FROM pending_changes WHERE kind='dir' AND item IN ('added','replaced')
 GROUP BY path COLLATE NOCASE HAVING COUNT(*)>1
)` + effectiveChangesFromSQL + ` AND c.kind='dir' AND c.item='added'`

func (d BatchDownloader) ResolveDirectoryAliases(ctx context.Context, db *sql.DB, retry bool) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	query := directoryAliasesSQL + ` AND c.download_status NOT IN ('APPLIED','BLOCKED')`
	if retry {
		query = directoryAliasesSQL + ` AND c.download_status='BLOCKED'`
	}
	rows, err := db.Query(query)
	if err != nil {
		return err
	}
	defer rows.Close()
	var dirs []directoryCandidate
	for rows.Next() {
		var dir directoryCandidate
		if err := rows.Scan(&dir.Rel, &dir.Status, &dir.Multiple); err != nil {
			return err
		}
		if err := validateRel(dir.Rel); err != nil {
			return err
		}
		// 普通的新增目录在本地不存在，无需逐目录请求服务器或在内存中保留整个清单。
		if !retry && !dir.Multiple {
			dst := filepath.Join(filepath.Dir(d.Stage), filepath.FromSlash(dir.Rel))
			if _, err := os.Lstat(dst); os.IsNotExist(err) {
				continue
			}
		}
		dirs = append(dirs, dir)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := d.expandAlias(ctx, db, dir); err != nil {
			return err
		}
	}
	return nil
}

// 浅层 Diff 可能只包含新增目录本身。按固定目标版本列出直属条目，避免误收同名目录混入的暂存文件。
func (d BatchDownloader) expandAlias(ctx context.Context, db *sql.DB, dir directoryCandidate) error {
	root := filepath.Dir(d.Stage)
	dst := filepath.Join(root, filepath.FromSlash(dir.Rel))
	block := func(cause error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return recordFailure(db, dir.Rel, "BLOCKED", "merge", cause)
	}
	if dir.Multiple {
		return block(fmt.Errorf("multiple new SVN directories share the Windows path %s", dir.Rel))
	}
	if err := ensureNoSymlinkParents(root, dst); err != nil {
		return block(err)
	}
	info, err := os.Lstat(dst)
	if err != nil && !os.IsNotExist(err) {
		return block(err)
	}
	source := SVNDiffSource{Repository: d.Repository, To: d.Revision, IdleTimeout: d.Options.DiffIdleTimeout}
	shared := false
	if err == nil && info.IsDir() {
		// 另一种拼写下的目录如果完全没改动，Diff 里没有任何记录。只对本地已存在的目录查询父目录。
		parent := ""
		if i := strings.LastIndexByte(dir.Rel, '/'); i >= 0 {
			parent = dir.Rel[:i]
		}
		err = source.Directories(ctx, DiffJob{Path: parent}, func(rel string) error {
			if rel == dir.Rel || !strings.EqualFold(rel, dir.Rel) {
				return nil
			}
			alias, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel)))
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			shared = shared || err == nil && os.SameFile(info, alias)
			return nil
		})
		if err != nil {
			return block(err)
		}
	}
	if !shared {
		if dir.Status == "BLOCKED" {
			_, err = db.Exec(`UPDATE pending_changes SET download_status='PENDING',last_error='' WHERE path=?`, dir.Rel)
			return err
		}
		return nil
	}
	args := []string{"list", "--xml", "--depth", "immediates", pinnedURL(repositoryURL(d.Repository, dir.Rel), d.Revision)}
	var children []Change
	err = source.stream(ctx, args, xmlListing{"lists", "list", "entry"}, func(e svnEntry) error {
		if validateRel(e.Name) != nil || strings.Contains(e.Name, "/") || (e.Kind != "file" && e.Kind != "dir") {
			return fmt.Errorf("invalid SVN directory entry %q", e.Name)
		}
		if _, err := os.Lstat(filepath.Join(dst, e.Name)); err == nil {
			return fmt.Errorf("cannot safely merge existing name %s/%s", dir.Rel, e.Name)
		} else if !os.IsNotExist(err) {
			return err
		}
		children = append(children, Change{Rel: dir.Rel + "/" + e.Name, Item: "added", Kind: e.Kind})
		return nil
	})
	if err != nil {
		return block(err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// MERGED 只解除这一父目录的子路径过滤。未成功列完整时不能提交部分清单。
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, ch := range children {
		var duplicate bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pending_changes WHERE path=? COLLATE NOCASE AND path<>?)`, ch.Rel, ch.Rel).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate {
			if err := tx.Rollback(); err != nil {
				return err
			}
			return block(fmt.Errorf("conflicting Windows paths for %s", ch.Rel))
		}
		if _, err := tx.Exec(upsertChangeSQL, ch.Rel, ch.Item, ch.Kind); err != nil {
			return err
		}
		if dir.Status == "STAGED" && pathExists(d.destination(ch.Rel)) {
			if _, err := tx.Exec(`UPDATE pending_changes SET download_status='STAGED',last_error='' WHERE path=? AND download_status='PENDING'`, ch.Rel); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`UPDATE pending_changes SET download_status='MERGED',last_error='' WHERE path=?`, dir.Rel); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE update_session SET raw_paths=(SELECT COUNT(*) FROM pending_changes) WHERE id=1`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.Report.log("merging %s into existing directory, %d immediate entries", dir.Rel, len(children))
	return nil
}
