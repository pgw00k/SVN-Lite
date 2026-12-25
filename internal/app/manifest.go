package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const manifestName = ".svn-lite.json"

type FileRecord struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}
type Manifest struct {
	Version    int                   `json:"version"`
	Repository string                `json:"repository"`
	Revision   int64                 `json:"revision"`
	LastSync   time.Time             `json:"last_sync"`
	Inventory  string                `json:"inventory"` // "none" or "full"
	Files      map[string]FileRecord `json:"files,omitempty"`
}

func hashFile(path string) (FileRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return FileRecord{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return FileRecord{}, err
	}
	return FileRecord{Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

func buildManifest(root, repository string, revision int64) (*Manifest, error) {
	m := &Manifest{Version: 1, Repository: repository, Revision: revision, LastSync: time.Now().UTC(), Inventory: "full", Files: map[string]FileRecord{}}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		base := filepath.Base(path)
		if rel == manifestName || base == manifestName+".tmp" || base == ".svn-lite.lock" || base == transactionName || base == transactionName+".tmp" || base == manifestName+".recover" || base == manifestName+".bak" || strings.HasPrefix(base, ".svn-lite-tmp-") {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink encountered at %s; this version does not support symlinks", rel)
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rec, err := hashFile(path)
		if err != nil {
			return err
		}
		m.Files[filepath.ToSlash(rel)] = rec
		return nil
	})
	return m, err
}

func saveManifest(root string, m *Manifest) error {
	tmp := filepath.Join(root, manifestName+".tmp")
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	dst := filepath.Join(root, manifestName)
	backup := dst + ".bak"
	_ = os.Remove(backup)
	if _, statErr := os.Stat(dst); statErr == nil {
		if err := os.Rename(dst, backup); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	} else if !os.IsNotExist(statErr) {
		_ = os.Remove(tmp)
		return statErr
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Rename(backup, dst)
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Remove(backup)
	return nil
}

func loadManifest(root string) (*Manifest, error) {
	data, err := os.ReadFile(filepath.Join(root, manifestName))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", manifestName, err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m.Version != 1 {
		return nil, fmt.Errorf("unsupported manifest version %d", m.Version)
	}
	if m.Repository == "" || m.Revision < 0 {
		return nil, fmt.Errorf("invalid manifest metadata")
	}
	if m.Inventory == "" {
		if len(m.Files) > 0 {
			m.Inventory = "full"
		} else {
			m.Inventory = "none"
		}
	}
	if m.Inventory != "none" && m.Inventory != "full" {
		return nil, fmt.Errorf("unsupported inventory mode %q", m.Inventory)
	}
	if m.Inventory == "none" {
		m.Files = nil
	}
	for rel := range m.Files {
		if err := validateRel(rel); err != nil {
			return nil, fmt.Errorf("invalid manifest path: %w", err)
		}
	}
	return &m, nil
}
