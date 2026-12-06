package cache

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The cache is derived, rebuildable local state (D-360), shared by every hactl
// process of an instance — a terminal and an MCP server at once (H-26). These
// tests hold what D-366 asks of it.

// writerPair is two connections of two processes to one cache database: hold
// takes the first's write lock and returns its commit; write is the second's,
// and stored counts the rows the second wrote, read back.
type writerPair struct {
	hold     func() (release func() error, err error)
	write    func() error
	stored   func() (int, error)
	closeAll func()
}

func countRows(ctx context.Context, db *sql.DB, query string) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, query).Scan(&n)
	return n, err
}

func holdWith(ctx context.Context, db *sql.DB, stmt string) func() (func() error, error) {
	return func() (func() error, error) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return nil, err
		}
		return tx.Commit, nil
	}
}

func tracesPair(ctx context.Context, t *testing.T, dir string) writerPair {
	t.Helper()
	a, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	return writerPair{
		hold:     holdWith(ctx, a.db, `INSERT OR REPLACE INTO meta (key, value) VALUES ('holder', 'a')`),
		write:    func() error { return b.SetMeta(ctx, "writer", "b") },
		stored: func() (int, error) {
			return countRows(ctx, b.db, `SELECT count(*) FROM meta WHERE key = 'writer' AND value = 'b'`)
		},
		closeAll: func() { _ = a.Close(); _ = b.Close() },
	}
}

func timeseriesPair(ctx context.Context, t *testing.T, dir string) writerPair {
	t.Helper()
	a, err := OpenTS(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenTS(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	return writerPair{
		hold: holdWith(ctx, a.db, `INSERT OR IGNORE INTO samples (entity_id, time, value) VALUES ('sensor.a', 't0', 1)`),
		write: func() error {
			return b.StoreSamples(ctx, "sensor.b", []time.Time{time.Unix(0, 0)}, []float64{2})
		},
		stored: func() (int, error) {
			return countRows(ctx, b.db, `SELECT count(*) FROM samples WHERE entity_id = 'sensor.b'`)
		},
		closeAll: func() { _ = a.Close(); _ = b.Close() },
	}
}

// TestStoreWaitsForAnotherWriter (D-366a): a second process writing while the
// first holds the write lock waits for it instead of failing at once with
// "database is locked".
func TestStoreWaitsForAnotherWriter(t *testing.T) {
	for name, pair := range map[string]func(context.Context, *testing.T, string) writerPair{
		"traces.db":     tracesPair,
		"timeseries.db": timeseriesPair,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p := pair(ctx, t, t.TempDir())
			defer p.closeAll()
			release, err := p.hold()
			if err != nil {
				t.Fatalf("taking the write lock: %v", err)
			}
			done := make(chan error, 1)
			go func() {
				time.Sleep(300 * time.Millisecond)
				done <- release()
			}()
			if err := p.write(); err != nil {
				t.Errorf("a second writer failed instead of waiting for the first: %v", err)
			}
			if err := <-done; err != nil {
				t.Errorf("the first writer's commit: %v", err)
			}
			if n, err := p.stored(); err != nil || n != 1 {
				t.Errorf("the second writer's row read back: %d rows, %v; want 1", n, err)
			}
		})
	}
}

// TestCacheFilesAreReplacedWhole (D-366b): ids.json's and logs.jsonl's
// rewrites go through a temporary file and a rename, so a reader never sees
// half of one and a crash leaves the old file or the new one.
func TestCacheFilesAreReplacedWhole(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err = s.RefreshLogs(ctx, "old\n"); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(s.logPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RefreshLogs(ctx, "new\n"); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(s.logPath)
	if err != nil {
		t.Fatal(err)
	}
	// A rename puts a new file in place; a rewrite in place keeps the inode.
	if os.SameFile(before, after) {
		t.Error("RefreshLogs rewrote logs.jsonl in place; a crash or a concurrent reader can see half a file")
	}
	if got, _ := s.ReadLogs(); got != "new\n" {
		t.Errorf("logs after the refresh = %q", got)
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, "cache", "*.tmp*"))
	if len(leftovers) != 0 {
		t.Errorf("temporary files left behind: %v", leftovers)
	}
}

// TestRemoveDamagedDatabase (D-366c): a cache database that is not a database
// any more is recognised as damaged, and RemoveFiles removes it with its WAL
// and shared-memory files — and nothing else in the cache directory.
func TestRemoveDamagedDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"traces.db", "timeseries.db"} {
		if err := os.WriteFile(filepath.Join(cacheDir, name), []byte(strings.Repeat("not a database ", 400)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, name+"-wal"), []byte("junk"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	keep := filepath.Join(cacheDir, "policy-audit.jsonl")
	if err := os.WriteFile(keep, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Open(ctx, dir)
	if err == nil {
		t.Fatal("precondition: Open accepted a damaged traces.db")
	}
	if !IsDamaged(err) {
		t.Errorf("IsDamaged(%v) = false for a file that is not a database", err)
	}
	if _, tsErr := OpenTS(ctx, dir); !IsDamaged(tsErr) {
		t.Errorf("IsDamaged(%v) = false for a timeseries file that is not a database", tsErr)
	}
	if IsDamaged(os.ErrPermission) {
		t.Error("IsDamaged says yes to an error that is not SQLite's")
	}

	if err = RemoveFiles(dir); err != nil {
		t.Fatalf("RemoveFiles: %v", err)
	}
	for _, name := range []string{"traces.db", "traces.db-wal", "timeseries.db", "timeseries.db-wal"} {
		if _, statErr := os.Stat(filepath.Join(cacheDir, name)); !os.IsNotExist(statErr) {
			t.Errorf("%s survived (%v)", name, statErr)
		}
	}
	if _, err = os.Stat(keep); err != nil {
		t.Errorf("RemoveFiles touched a file that is not the cache package's: %v", err)
	}
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("the cache does not open again after the damaged files are gone: %v", err)
	}
	_ = s.Close()
}
