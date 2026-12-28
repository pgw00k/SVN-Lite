package app

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Adopt registers an existing local snapshot without downloading it.
// The supplied URL and revision are assertions by the operator: SVN-Lite cannot
// infer the provenance of arbitrary files from their contents.
func Adopt(ctx context.Context, target, repository string, revision int64) error {
	_ = ctx
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	info, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("target directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("target must be a directory")
	}

	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if err := recoverTransaction(root); err != nil {
		return err
	}

	if _, err := os.Lstat(filepath.Join(root, manifestName)); err == nil {
		return fmt.Errorf("%s already exists; use info/update instead", manifestName)
	} else if !os.IsNotExist(err) {
		return err
	}

	// Do not silently register a Subversion working copy: the purpose of this
	// tool is to manage plain directories without .svn metadata.
	if _, err := os.Lstat(filepath.Join(root, ".svn")); err == nil {
		return fmt.Errorf("target contains .svn; export it first (svn export) or use a clean exported directory")
	} else if !os.IsNotExist(err) {
		return err
	}

	if err := validateRepositoryURL(repository); err != nil {
		return err
	}
	// Metadata-only adoption: do not recursively walk or hash this tree.
	// This is essential for million-file and multi-hundred-GB deployments.
	m := &Manifest{
		Version: 1, Repository: repository, Revision: revision,
		LastSync: time.Now().UTC(), Inventory: "none",
	}
	fmt.Printf("Adopting directory in fast mode (no file scan): %s\\n", root)
	if err := saveManifest(root, m); err != nil {
		return err
	}
	if err := initLocalDB(root, repository, revision); err != nil {
		return err
	}
	fmt.Printf("Adopt complete: revision %d. Existing files were not read or hashed.\\n", revision)
	fmt.Println("The declared revision is an operator assertion; ensure the directory really matches it before running update.")
	return nil
}

func SetURL(ctx context.Context, target, repository string) error {
	_ = ctx
	if err := validateRepositoryURL(repository); err != nil {
		return err
	}
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if err := recoverTransaction(root); err != nil {
		return err
	}
	if _, _, _, active, err := getActiveSession(root); err != nil {
		return err
	} else if active {
		return fmt.Errorf("cannot change repository URL or declared revision while an update session is active; resume or discard the session first")
	}
	m, err := loadManifest(root)
	if err != nil {
		return err
	}
	old := m.Repository
	if old == repository {
		fmt.Println("Repository URL is unchanged.")
		return nil
	}
	m.Repository = repository
	m.Inventory = "none"
	m.LastSync = time.Now().UTC()
	if err := saveManifest(root, m); err != nil {
		return err
	}
	if err := markInventoryNone(root, repository, m.Revision); err != nil {
		return err
	}
	fmt.Printf("Repository URL changed:\n  old: %s\n  new: %s\n", old, repository)
	fmt.Printf("Local revision remains %d. Ensure the new URL represents the same repository path and revision lineage before running update.\n", m.Revision)
	return nil
}

// SetRevision explicitly re-labels the current files as a specified repository
// revision. It does not fetch or compare repository content.
func SetRevision(ctx context.Context, target string, revision int64) error {
	_ = ctx
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if err := recoverTransaction(root); err != nil {
		return err
	}
	if _, _, _, active, err := getActiveSession(root); err != nil {
		return err
	} else if active {
		return fmt.Errorf("cannot change repository URL or declared revision while an update session is active; resume or discard the session first")
	}
	m, err := loadManifest(root)
	if err != nil {
		return err
	}
	old := m.Revision
	m.Revision = revision
	m.Inventory = "none"
	m.LastSync = time.Now().UTC()
	if err := saveManifest(root, m); err != nil {
		return err
	}
	if err := markInventoryNone(root, m.Repository, revision); err != nil {
		return err
	}
	fmt.Printf("Declared local revision: %d -> %d\n", old, revision)
	fmt.Println("Warning: no files were downloaded or compared. This is an explicit operator assertion.")
	return nil
}

func validateRepositoryURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "svn" && u.Scheme != "svn+ssh" && u.Scheme != "file") || u.Host == "" && u.Scheme != "file" {
		return fmt.Errorf("unsupported or invalid SVN URL %q", raw)
	}
	if strings.Contains(raw, "\n") || strings.Contains(raw, "\r") {
		return fmt.Errorf("invalid SVN URL")
	}
	return nil
}

// DiscardSession removes only the explicitly recorded incomplete update stage.
// It refuses to run while a filesystem transaction journal is present.
func DiscardSession(target string) error {
	root, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	unlock, err := acquireLock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Stat(filepath.Join(root, transactionName)); err == nil {
		return fmt.Errorf("an active filesystem transaction journal exists; run update to recover it before discarding the session")
	} else if !os.IsNotExist(err) {
		return err
	}
	stageName, from, to, ok, err := getActiveSession(root)
	if err != nil {
		return err
	}
	if !ok {
		fmt.Println("No resumable update session.")
		return nil
	}
	if filepath.Base(stageName) != stageName || !strings.HasPrefix(stageName, ".svn-lite-tmp-") {
		return fmt.Errorf("invalid session stage name %q", stageName)
	}
	stage := filepath.Join(root, stageName)
	if _, err := os.Stat(stage); err != nil {
		return fmt.Errorf("session staging directory is missing; cannot safely determine whether files were already applied: %w", err)
	}
	db, openErr := openLocalDB(stage)
	if openErr != nil {
		return openErr
	}
	var applied int64
	queryErr := db.db.QueryRow(`SELECT COUNT(*) FROM pending_changes WHERE download_status='APPLIED'`).Scan(&applied)
	db.close()
	if queryErr != nil {
		return queryErr
	}
	if applied > 0 {
		return fmt.Errorf("session has already applied %d paths; discarding would leave a mixed-revision directory. Resume the same update target instead", applied)
	}
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := clearActiveSession(root); err != nil {
		return err
	}
	fmt.Printf("Discarded update session r%d:r%d and its staged changed files.\\n", from, to)
	return nil
}
