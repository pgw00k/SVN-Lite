package app

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type workingCopyInfoXML struct {
	Entries []struct {
		Revision string `xml:"revision,attr"`
		URL      string `xml:"url"`
		WCInfo   struct {
			Root string `xml:"wcroot-abspath"`
		} `xml:"wc-info"`
	} `xml:"entry"`
}

type workingCopyStatusXML struct {
	Targets []struct {
		Entries []struct {
			Path     string `xml:"path,attr"`
			WCStatus struct {
				Item           string `xml:"item,attr"`
				Props          string `xml:"props,attr"`
				Switched       string `xml:"switched,attr"`
				TreeConflicted string `xml:"tree-conflicted,attr"`
			} `xml:"wc-status"`
		} `xml:"entry"`
	} `xml:"target"`
}

type WorkingCopyInfo struct {
	Root     string
	URL      string
	Revision int64
}

func inspectWorkingCopy(ctx context.Context, target string) (WorkingCopyInfo, error) {
	root, err := filepath.Abs(target)
	if err != nil {
		return WorkingCopyInfo{}, err
	}
	st, err := os.Lstat(root)
	if err != nil {
		return WorkingCopyInfo{}, err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return WorkingCopyInfo{}, fmt.Errorf("target must be a real directory, not a symlink")
	}
	out, err := runSVN(ctx, "info", "--xml", "--depth", "infinity", root)
	if err != nil {
		return WorkingCopyInfo{}, fmt.Errorf("not a readable SVN working copy: %w", err)
	}
	var info workingCopyInfoXML
	if err := xml.Unmarshal(out, &info); err != nil {
		return WorkingCopyInfo{}, fmt.Errorf("parse svn info: %w", err)
	}
	if len(info.Entries) == 0 {
		return WorkingCopyInfo{}, fmt.Errorf("svn info returned no working-copy entries")
	}

	first := info.Entries[0]
	rev, err := parseRevision(first.Revision)
	if err != nil {
		return WorkingCopyInfo{}, err
	}
	wcRoot, err := filepath.Abs(first.WCInfo.Root)
	if err != nil {
		return WorkingCopyInfo{}, fmt.Errorf("cannot determine working-copy root: %w", err)
	}
	if !samePath(wcRoot, root) {
		return WorkingCopyInfo{}, fmt.Errorf("target is not the working-copy root (actual root: %s); specify the root directory", wcRoot)
	}
	if first.URL == "" {
		return WorkingCopyInfo{}, fmt.Errorf("SVN working-copy URL is empty")
	}

	// Incremental revision ranges are only safe for a uniform-revision,
	// non-switched working copy rooted at one URL.
	for _, entry := range info.Entries {
		r, err := parseRevision(entry.Revision)
		if err != nil {
			return WorkingCopyInfo{}, err
		}
		if r != rev {
			return WorkingCopyInfo{}, fmt.Errorf("working copy has mixed revisions (%d and %d); run svn update to a uniform revision first", rev, r)
		}
		if entry.URL != "" && entry.URL != first.URL && !strings.HasPrefix(entry.URL, strings.TrimSuffix(first.URL, "/")+"/") {
			return WorkingCopyInfo{}, fmt.Errorf("working copy contains a switched path or external URL: %s", entry.URL)
		}
	}
	return WorkingCopyInfo{Root: root, URL: first.URL, Revision: rev}, nil
}

func parseRevision(s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("SVN info entry has no base revision")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid SVN base revision %q", s)
	}
	return n, nil
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if os.PathSeparator == '\\' {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func ensureWorkingCopyClean(ctx context.Context, root string) error {
	out, err := runSVN(ctx, "status", "--xml", "--no-ignore", root)
	if err != nil {
		return fmt.Errorf("svn status failed: %w", err)
	}
	var status workingCopyStatusXML
	if err := xml.Unmarshal(out, &status); err != nil {
		return fmt.Errorf("parse svn status: %w", err)
	}
	var dirty []string
	for _, target := range status.Targets {
		for _, entry := range target.Entries {
			item := entry.WCStatus.Item
			props := entry.WCStatus.Props
			if item == "" {
				item = "unknown"
			}
			if item != "normal" && item != "none" || props != "" && props != "none" || entry.WCStatus.Switched == "true" || entry.WCStatus.TreeConflicted == "true" {
				p := entry.Path
				if p == "" {
					p = root
				}
				dirty = append(dirty, fmt.Sprintf("%s (%s, props=%s)", p, item, props))
			}
		}
	}
	if len(dirty) > 0 {
		const max = 12
		if len(dirty) > max {
			dirty = append(dirty[:max], fmt.Sprintf("... and %d more", len(dirty)-max))
		}
		return fmt.Errorf("working copy is not clean; commit/revert or remove unversioned/ignored files before migration:\n  %s", strings.Join(dirty, "\n  "))
	}
	return nil
}

// MigrateWorkingCopy detects a clean, uniform SVN working copy and converts it
// in-place to an SVN-Lite snapshot. It exports the local working copy to a
// sibling staging directory, then swaps directories only after validation.
func MigrateWorkingCopy(ctx context.Context, target string) error {
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()

	if _, err := os.Lstat(filepath.Join(root, manifestName)); err == nil {
		return fmt.Errorf("target is already managed by SVN-Lite")
	} else if !os.IsNotExist(err) {
		return err
	}

	info, err := inspectWorkingCopy(ctx, root)
	if err != nil {
		return err
	}
	if err := ensureWorkingCopyClean(ctx, root); err != nil {
		return err
	}

	parent := filepath.Dir(root)
	stage, err := os.MkdirTemp(parent, ".svn-lite-migrate-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)

	// Export from the local working copy, not from the server. This avoids
	// downloading the whole project again while stripping all .svn metadata.
	// SVN requires the export destination not to exist.
	if err := os.Remove(stage); err != nil {
		return err
	}
	if _, err := runSVN(ctx, "export", root, stage); err != nil {
		return fmt.Errorf("export clean working copy: %w", err)
	}
	m := &Manifest{Version: 1, Repository: info.URL, Revision: info.Revision, LastSync: time.Now().UTC(), Inventory: "none"}
	if err := saveManifest(stage, m); err != nil {
		return err
	}
	if err := initLocalDB(stage, info.URL, info.Revision); err != nil {
		return err
	}

	backup := root + ".svn-lite-wc-backup"
	if _, err := os.Lstat(backup); err == nil {
		return fmt.Errorf("migration backup already exists: %s; inspect it before retrying", backup)
	} else if !os.IsNotExist(err) {
		return err
	}

	if err := os.Rename(root, backup); err != nil {
		return fmt.Errorf("move original working copy to backup: %w", err)
	}
	if err := os.Rename(stage, root); err != nil {
		restoreErr := os.Rename(backup, root)
		if restoreErr != nil {
			return fmt.Errorf("install exported snapshot failed: %v; restoring original working copy also failed: %w (original remains at %s)", err, restoreErr, backup)
		}
		return fmt.Errorf("install exported snapshot: %w (original working copy restored)", err)
	}
	if err := os.RemoveAll(backup); err != nil {
		return fmt.Errorf("SVN-Lite snapshot installed, but old working-copy backup could not be removed: %w; backup: %s", err, backup)
	}
	fmt.Printf("Migration complete: %s\nRepository: %s\nRevision: %d\n", root, info.URL, info.Revision)
	fmt.Println("The working copy has been replaced by a plain SVN-Lite directory; no .svn metadata remains.")
	return nil
}
