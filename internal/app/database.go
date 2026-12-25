package app

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const databaseName = ".svn-lite.db"

type localDB struct{ db *sql.DB }

func openLocalDB(root string) (*localDB, error) {
	path := filepath.Join(root, databaseName)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA synchronous=FULL; PRAGMA busy_timeout=10000;`); err != nil {
		db.Close()
		return nil, err
	}
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS metadata (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS files (
  path TEXT PRIMARY KEY,
  size INTEGER NOT NULL,
  mtime_ns INTEGER NOT NULL,
  sha256 TEXT NOT NULL,
  mode INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_files_size ON files(size);
CREATE TABLE IF NOT EXISTS pending_changes (
  path TEXT PRIMARY KEY,
  item TEXT NOT NULL,
  kind TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS txn_entries (
  seq INTEGER PRIMARY KEY AUTOINCREMENT,
  path TEXT NOT NULL,
  existed INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pending_path ON pending_changes(path);
CREATE INDEX IF NOT EXISTS idx_pending_directory_ops ON pending_changes(path)
  WHERE kind='dir' AND item IN ('added','replaced','deleted');
`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &localDB{db: db}, nil
}

func (l *localDB) close() { _ = l.db.Close() }

func initLocalDB(root string, repository string, revision int64) error {
	l, err := openLocalDB(root)
	if err != nil {
		return err
	}
	defer l.close()
	_, err = l.db.Exec(`INSERT INTO metadata(key,value) VALUES
('schema_version','1'),('repository',?),('revision',?),('inventory','none'),('updated_at',?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		repository, fmt.Sprint(revision), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

func setDBMetadata(root, key, value string) error {
	l, err := openLocalDB(root)
	if err != nil {
		return err
	}
	defer l.close()
	_, err = l.db.Exec(`INSERT INTO metadata(key,value) VALUES(?,?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

func markInventoryNone(root, repository string, revision int64) error {
	l, err := openLocalDB(root)
	if err != nil {
		return err
	}
	defer l.close()
	tx, err := l.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Keep old rows as stale diagnostics/cache; inventory=none prevents verify
	// from treating them as authoritative. Retaining them also makes rollback
	// safe if a crash occurs between manifest commit and transaction cleanup.
	values := map[string]string{"repository": repository, "revision": fmt.Sprint(revision), "inventory": "none", "updated_at": time.Now().UTC().Format(time.RFC3339Nano)}
	for k, v := range values {
		if _, err := tx.Exec(`INSERT INTO metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func inventoryMode(root string) (string, error) {
	l, err := openLocalDB(root)
	if err != nil {
		return "", err
	}
	defer l.close()
	var mode string
	err = l.db.QueryRow(`SELECT value FROM metadata WHERE key='inventory'`).Scan(&mode)
	return mode, err
}

func putFileRecord(tx *sql.Tx, rel string, info os.FileInfo, rec FileRecord) error {
	_, err := tx.Exec(`INSERT INTO files(path,size,mtime_ns,sha256,mode) VALUES(?,?,?,?,?)
ON CONFLICT(path) DO UPDATE SET size=excluded.size,mtime_ns=excluded.mtime_ns,sha256=excluded.sha256,mode=excluded.mode`,
		rel, rec.Size, info.ModTime().UnixNano(), rec.SHA256, int64(info.Mode()))
	return err
}
