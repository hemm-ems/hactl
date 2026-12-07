package writer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hemm-ems/hactl/internal/companion"
	"github.com/hemm-ems/hactl/internal/haapi"
)

// scriptRig is the companion's script route and HA's script.reload, recording
// every request in order.
type scriptRig struct {
	mu         sync.Mutex
	calls      []string
	failPut    bool
	failReload bool
}

func (r *scriptRig) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.calls = append(r.calls, req.Method+" "+req.URL.Path+"?"+req.URL.RawQuery)
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodPut && req.URL.Path == "/v1/config/script":
			if r.failPut && req.URL.Query().Get("dry_run") == "false" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = fmt.Fprint(w, `{"detail":"no"}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"status":"ok","diff":"--- a\n+++ b\n-alias: Old\n+alias: New\n"}`)
		case req.Method == http.MethodPost && req.URL.Path == "/api/services/script/reload":
			if r.failReload {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"message":"reload broke"}`)
				return
			}
			_, _ = fmt.Fprint(w, `[]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (r *scriptRig) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func scriptObject() Object {
	return Object{
		Kind:   Script,
		ID:     "kino_start",
		Text:   "alias: New\nsequence: []\n",
		Config: map[string]any{"alias": "New", "sequence": []any{}},
		Stored: "alias: Old\nsequence: []\n",
	}
}

// TestScriptCommitPreviewRehearsesAndWritesNothing — the preview is the
// companion's dry run of the same PUT, and nothing else.
func TestScriptCommitPreviewRehearsesAndWritesNothing(t *testing.T) {
	rig := &scriptRig{}
	srv := rig.server(t)
	dir := filepath.Join(t.TempDir(), "backups")
	res, err := writerFor(srv, dir).Commit(context.Background(), scriptObject(), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || res.WriterChangedLines != 2 || res.BackupPath != "" {
		t.Errorf("preview result = %+v", res)
	}
	if got, want := rig.sent(), []string{"PUT /v1/config/script?dry_run=true&id=kino_start"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Errorf("the preview created the backup directory (%v)", statErr)
	}
}

// TestScriptCommitBacksUpTheStoredTextThenWritesThenReloads — H-5 for scripts:
// the backup is the text the caller read, under <stamp>_script_<key>.yaml,
// before the write; the reload is hactl's own script.reload (D-73).
func TestScriptCommitBacksUpTheStoredTextThenWritesThenReloads(t *testing.T) {
	rig := &scriptRig{}
	srv := rig.server(t)
	dir := filepath.Join(t.TempDir(), "backups")
	res, err := writerFor(srv, dir).Commit(context.Background(), scriptObject(), true, true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Reloaded || res.ID != "kino_start" || !res.Validated {
		t.Errorf("result = %+v", res)
	}
	if !regexp.MustCompile(`^[0-9T.-]+_script_kino_start\.yaml$`).MatchString(filepath.Base(res.BackupPath)) {
		t.Errorf("backup name %q", res.BackupPath)
	}
	data, err := os.ReadFile(res.BackupPath)
	if err != nil || string(data) != "alias: Old\nsequence: []\n" {
		t.Errorf("backup content %q (%v), want the stored text", data, err)
	}
	want := []string{"PUT /v1/config/script?dry_run=false&id=kino_start", "POST /api/services/script/reload?"}
	if got := rig.sent(); !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// TestScriptCommitRefusesToWriteWithoutABackup — the script half of H-5.
func TestScriptCommitRefusesToWriteWithoutABackup(t *testing.T) {
	rig := &scriptRig{}
	srv := rig.server(t)
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := writerFor(srv, filepath.Join(blocker, "backups")).Commit(context.Background(), scriptObject(), true, true)
	if err == nil || !strings.HasPrefix(err.Error(), "refusing to write without a backup: ") {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if got := rig.sent(); len(got) != 0 {
		t.Errorf("sent %q after a failed backup, want nothing", got)
	}
}

// TestScriptCommitFailures — a failed write keeps its backup and reloads
// nothing; a failed reload is reported in the result, not raised.
func TestScriptCommitFailures(t *testing.T) {
	t.Run("write", func(t *testing.T) {
		rig := &scriptRig{failPut: true}
		srv := rig.server(t)
		dir := filepath.Join(t.TempDir(), "backups")
		_, err := writerFor(srv, dir).Commit(context.Background(), scriptObject(), true, true)
		if err == nil || !strings.HasPrefix(err.Error(), "writing script: ") {
			t.Fatalf("err = %v", err)
		}
		if got := rig.sent(); len(got) != 1 {
			t.Errorf("sent %q, want only the write", got)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Errorf("backups = %d, want the one taken before the write", len(entries))
		}
	})
	t.Run("reload", func(t *testing.T) {
		rig := &scriptRig{failReload: true}
		srv := rig.server(t)
		res, err := writerFor(srv, filepath.Join(t.TempDir(), "backups")).Commit(context.Background(), scriptObject(), true, true)
		if err != nil {
			t.Fatal(err)
		}
		if res.Reloaded || res.ReloadError == "" {
			t.Errorf("result = %+v, want the failed reload reported", res)
		}
	})
}

// TestScriptCheck — a rejected sequence is an error in both modes; a check
// that could not run is a skip in the preview and a refusal under --confirm.
func TestScriptCheck(t *testing.T) {
	ctx := context.Background()
	noWS := New(haapi.New("http://localhost", "tok"), nil, companion.New("http://localhost", "tok"), "")
	if ok, err := noWS.Check(ctx, scriptObject(), false); ok || err != nil {
		t.Errorf("preview without a validator = (%v, %v), want a skip", ok, err)
	}
	if _, err := noWS.Check(ctx, scriptObject(), true); err == nil || err.Error() != "script validation unavailable; refusing confirmed apply" {
		t.Errorf("confirm without a validator: err = %v", err)
	}
	// An automation is written without the check, as auto apply always was.
	auto := Object{Kind: Automation, ID: "a", Config: map[string]any{"actions": []any{}}}
	if ok, err := noWS.Check(ctx, auto, true); ok || err != nil {
		t.Errorf("automation confirm without a validator = (%v, %v), want a skip", ok, err)
	}

	srv := startValidateWSServer(t, map[string]any{"actions": map[string]any{"valid": false, "error": "bad action"}})
	defer srv.Close()
	ws := connectValidateWS(t, srv)
	defer func() { _ = ws.Close() }()
	_, err := New(nil, ws, nil, "").Check(ctx, scriptObject(), false)
	if err == nil || err.Error() != "HA rejected the script sequence: bad action" {
		t.Errorf("rejected: err = %v", err)
	}
}
