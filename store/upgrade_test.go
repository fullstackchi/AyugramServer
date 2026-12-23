package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// oldData writes a database as version 7 of it was.
func oldData(t *testing.T, dir string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, FileName)+"?_pragma=journal_mode(WAL)")
	check(t, err)
	_, err = db.Exec(strings.Join(migrations[:7], "") + `PRAGMA user_version = 7;
		INSERT INTO accounts (user_id, name, state, log_id) VALUES (1000, 'Me', 'ok', 'log');
		WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 2000)
			INSERT INTO files (sha256, size, published, used) SELECT printf('%064x', i), i, i % 4 > 0, 5000 - i FROM n;
		WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 500)
			INSERT INTO messages (account, chat_type, chat_id, msg_id, body, expires) SELECT 1000, 0, 5, i, '{"text":"old"}', 0 FROM n`)
	check(t, errors.Join(err, db.Close()))
}

// upgraded opens a folder that was left in the middle of an upgrade. It must
// continue as if nothing had happened.
func upgraded(t *testing.T, dir string) {
	t.Helper()
	s, err := Open(dir)
	check(t, err)
	defer s.Close()
	var version, files, loose, messages int
	var ok string
	check(t, s.r.QueryRow(`SELECT (SELECT user_version FROM pragma_user_version), (SELECT count(*) FROM files),
		(SELECT count(*) FROM files INDEXED BY files_loose WHERE NOT published), (SELECT count(*) FROM messages), (SELECT integrity_check FROM pragma_integrity_check)`).
		Scan(&version, &files, &loose, &messages, &ok))
	if version != len(migrations) || files != 2000 || loose != 500 || messages != 500 || ok != "ok" {
		t.Error(version, files, loose, messages, ok)
	}
}

// The power fails at any moment of the upgrade: only the beginning of what
// SQLite wrote has reached the disk.
func TestUpgradeCrash(t *testing.T) {
	old := t.TempDir()
	oldData(t, old)
	db, err := sql.Open("sqlite", filepath.Join(old, FileName)+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	check(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	before, err := os.ReadFile(filepath.Join(old, FileName))
	check(t, err)
	check(t, (&Store{w: db}).migrate())
	wal, err := os.ReadFile(filepath.Join(old, FileName+"-wal"))
	check(t, err)
	if len(wal) < 10*4096 {
		t.Fatalf("only %d bytes were written", len(wal))
	}
	for part := range 25 {
		dir := t.TempDir()
		check(t, os.WriteFile(filepath.Join(dir, FileName), before, 0o600))
		check(t, os.WriteFile(filepath.Join(dir, FileName+"-wal"), wal[:len(wal)*part/24], 0o600))
		upgraded(t, dir)
	}
}

// The disk gets full at any moment of the upgrade.
func TestUpgradeFullDisk(t *testing.T) {
	full := 0
	for pages := 0; ; pages += 3 {
		dir := t.TempDir()
		oldData(t, dir)
		st, err := os.Stat(filepath.Join(dir, FileName))
		check(t, err)
		db, err := sql.Open("sqlite", fmt.Sprintf("%s?_pragma=max_page_count(%d)", filepath.Join(dir, FileName), int(st.Size())/4096+pages))
		check(t, err)
		err = (&Store{w: db}).migrate()
		check(t, db.Close())
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "full") {
			t.Fatal(err)
		}
		full++
		upgraded(t, dir)
	}
	if full < 3 {
		t.Error("the disk was full only", full, "times")
	}
}
