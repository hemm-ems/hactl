package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hemm-ems/hactl/internal/companion"
)

// --- #247 item 3 (D-347): a skipped file whose text cannot name the id ---

func ruledOutBad() companion.SkippedFile {
	return companion.SkippedFile{Location: "esphome/bad.yaml", Reason: companion.SkipUnparseable, Mentions: new(false)}
}

// TestSweepScopeRuledOutIsNotPartial — a skip with `mentions: false` is kept
// apart from the unread files: it makes nothing partial and is in none of the
// refusal's words. `mentions: true` and an absent `mentions` (unknown, or a
// companion older than the field) are the skip as before.
func TestSweepScopeRuledOutIsNotPartial(t *testing.T) {
	s := sweepScope{askedIDs: []string{"sensor.x"}}
	recordSkipped(&s, []companion.SkippedFile{ruledOutBad(),
		{Location: "themes", Reason: companion.SkipMissing, Mentions: new(false)}})
	if s.partial() || len(s.configSkipped) != 0 || len(s.unreadSources()) != 0 {
		t.Fatalf("a ruled-out file made the sweep partial: %+v", s)
	}
	if got, want := s.ruledOutClauses(), []string{"esphome/bad.yaml unread (unparseable) but its text does not contain sensor.x"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("ruledOutClauses = %q, want %q", got, want)
	}

	for name, f := range map[string]companion.SkippedFile{
		"mentions true":   {Location: "esphome/bad.yaml", Reason: companion.SkipUnparseable, Mentions: new(true)},
		"mentions absent": {Location: "esphome/bad.yaml", Reason: companion.SkipUnparseable},
	} {
		s := sweepScope{askedIDs: []string{"sensor.x"}}
		recordSkipped(&s, []companion.SkippedFile{f})
		if !s.partial() || len(s.configRuledOut) != 0 || s.configHalfName() != "1 config file(s)" {
			t.Errorf("%s: not counted as before: %+v", name, s)
		}
	}

	several := sweepScope{askedIDs: []string{"sensor.a", "sensor.b", "sensor.c"}}
	recordSkipped(&several, []companion.SkippedFile{ruledOutBad()})
	if got := several.ruledOutClauses()[0]; got != "esphome/bad.yaml unread (unparseable) but its text contains none of the 3 ids" {
		t.Errorf("several ids: %q", got)
	}
}

// TestSweepScopeRuledOutNeedsEveryAnswer — a search asks once per chunk of ids,
// and `mentions` answers a whole chunk: a file is ruled out only while every
// answer that named it said false, whichever came first. Named once either way.
func TestSweepScopeRuledOutNeedsEveryAnswer(t *testing.T) {
	counted := companion.SkippedFile{Location: "esphome/bad.yaml", Reason: companion.SkipUnparseable, Mentions: new(true)}
	for name, answers := range map[string][][]companion.SkippedFile{
		"false then true": {{ruledOutBad()}, {counted}, {ruledOutBad()}},
		"true then false": {{counted}, {ruledOutBad()}},
	} {
		var s sweepScope
		for _, a := range answers {
			recordSkipped(&s, a)
		}
		if !s.partial() || len(s.configSkipped) != 1 || len(s.configRuledOut) != 0 {
			t.Errorf("%s: configSkipped=%v configRuledOut=%v", name, s.configSkipped, s.configRuledOut)
		}
	}
	var s sweepScope
	for range 3 {
		recordSkipped(&s, []companion.SkippedFile{ruledOutBad()})
	}
	if s.partial() || len(s.configRuledOut) != 1 {
		t.Errorf("every answer false: configSkipped=%v configRuledOut=%v", s.configSkipped, s.configRuledOut)
	}
}

// TestEntityRefScopeNamesARuledOutFile — the `references` line of every delete
// keeps the config files searched and names the ruled-out file last, in its
// closing parentheses, as unread; beside a real exception it is still last.
func TestEntityRefScopeNamesARuledOutFile(t *testing.T) {
	refs := entityRefs{asked: true, coverage: searchCoverage{searched: []companion.SearchedSource{
		{Source: companion.RefSourceConfig, Present: true},
		{Source: companion.RefSourceESPHome, Present: true},
	}}}
	refs.scope.dash = dashboardScanScope{scanned: 4}
	refs.scope.askedIDs = []string{"sensor.x"}
	recordSkipped(&refs.scope, []companion.SkippedFile{ruledOutBad()})
	want := "the config files, esphome/, the energy configuration and 4 of 4 dashboard(s) " +
		"(esphome/bad.yaml unread (unparseable) but its text does not contain sensor.x)"
	if got := entityRefScope(refs); got != want {
		t.Errorf("entityRefScope =\n  %q\nwant\n  %q", got, want)
	}

	recordSkipped(&refs.scope, []companion.SkippedFile{{Location: "packages/x.yaml", Reason: companion.SkipCircular}})
	want = "the config files except packages/x.yaml (circular), esphome/, the energy configuration and 4 of 4 " +
		"dashboard(s) (esphome/bad.yaml unread (unparseable) but its text does not contain sensor.x)"
	if got := entityRefScope(refs); got != want {
		t.Errorf("beside an exception =\n  %q\nwant\n  %q", got, want)
	}
}

// TestEntDeleteGrepChunksFitOneRequestLine — each chunk travels as the pattern
// AND as `ids` (D-347), and aiohttp refuses a request line over 8,190 bytes.
// The shortest valid entity_ids are the worst case: the most separators and
// escapes per character of id.
func TestEntDeleteGrepChunksFitOneRequestLine(t *testing.T) {
	for _, format := range []string{"a.%d", "sensor.ghost_number_%04d"} {
		ids := make([]string, 0, 5000)
		for i := range 5000 {
			ids = append(ids, fmt.Sprintf(format, i))
		}
		seen := 0
		for _, chunk := range entDeleteGrepChunks(ids) {
			q := url.Values{"term": {entDeleteGrepTerm(chunk)}, "regex": {"true"},
				"sources": {strings.Join(companion.RefSourcesAll, ",")}, "ids": {strings.Join(chunk, ",")}}
			line := len("GET /v1/ref/grep?" + q.Encode() + " HTTP/1.1")
			if line > 8000 {
				t.Errorf("%s: a request line of %d bytes for %d ids", format, line, len(chunk))
			}
			seen += len(chunk)
		}
		if seen != len(ids) {
			t.Errorf("%s: chunks carry %d ids, want %d", format, seen, len(ids))
		}
	}
}

// TestEntDeleteIgnoresAFileThatCannotNameTheIDs is the real-house case: an
// ESPHome node with a prose line missing its `#` is unparseable, and its text
// names none of the ghosts. The delete sends the ids, no longer refuses, and
// still names the file as unread — in the text and in --json.
func TestEntDeleteIgnoresAFileThatCannotNameTheIDs(t *testing.T) {
	r := newEntDeleteRig(t, true)
	r.ghost("sensor.ghost_a", "template", "")
	r.grepBody = func(term string) string {
		return fmt.Sprintf(`{"term":%q,"regex":true,"hits":[],"total":0,"truncated":false,"sources":[],"searched":`+
			refSearchedAll+`,"skipped":[{"location":"esphome/bad.yaml","reason":"unparseable","mentions":false}]}`, term)
	}
	want := "none found in the config files, esphome/, the helpers' options, the energy configuration (none set up) " +
		"and 1 of 1 dashboard(s) (esphome/bad.yaml unread (unparseable) but its text does not contain sensor.ghost_a)"

	out, err := r.run("sensor.ghost_a")
	if err != nil {
		t.Fatalf("a file that cannot name the id refused the delete: %v\n%s", err, out)
	}
	if !strings.Contains(out, want) {
		t.Errorf("text preview does not name the file as unread:\n%s\nwant %q", out, want)
	}
	if fmt.Sprint(r.grepIDs) != "[sensor.ghost_a]" {
		t.Errorf("ids sent = %q", r.grepIDs)
	}

	out, err = r.run("sensor.ghost_a", "--json")
	if err != nil {
		t.Fatalf("--json: %v\n%s", err, out)
	}
	d, _ := decodeObject(t, out)["details"].(map[string]any)
	if ref, _ := d["references"].(string); ref != want {
		t.Errorf("references = %q\nwant         %q", ref, want)
	}

	// The same node, but its text names the ghost: refused as before.
	r.grepBody = func(term string) string {
		return fmt.Sprintf(`{"term":%q,"regex":true,"hits":[],"total":0,"truncated":false,"sources":[],"searched":`+
			refSearchedAll+`,"skipped":[{"location":"esphome/bad.yaml","reason":"unparseable","mentions":true}]}`, term)
	}
	if out, err := r.run("sensor.ghost_a"); err == nil || !strings.Contains(err.Error(), "1 config file(s) could not be read") {
		t.Errorf("mentions:true did not refuse as before: %v\n%s", err, out)
	}
}

// refScanIDsServer answers /v1/ref/scan with body and records the `ids` asked.
func refScanIDsServer(t *testing.T, body string, ids *[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*ids = append(*ids, r.URL.Query().Get("ids"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestRefScanReportsARuledOutFileWithoutRefusing — `ref scan <id>` sends the
// id; a ruled-out file is stated as `not a gap: …` above the answer and is no
// `partial sweep:`, and --json answers without --allow-partial.
func TestRefScanReportsARuledOutFileWithoutRefusing(t *testing.T) {
	body := `{"target":"sensor.dash_only","hits":[],
		"skipped":[{"location":"esphome/bad.yaml","reason":"unparseable","mentions":false}]}`
	var ids []string
	scanFixture(t, refScanIDsServer(t, body, &ids), dashboardConfigWith("sensor.dash_only"))

	var buf bytes.Buffer
	if err := runRefScan(context.Background(), &buf, "sensor.dash_only"); err != nil {
		t.Fatalf("text: %v", err)
	}
	out := buf.String()
	for _, want := range []string{
		"not a gap: these config file(s) could not be read, but their text does not contain sensor.dash_only:\n" +
			"  esphome/bad.yaml: unparseable\n",
		"views[0].cards[0].entity",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q\n%s", want, out)
		}
	}
	if strings.Contains(out, "partial sweep") {
		t.Errorf("a ruled-out file is not a partial sweep:\n%s", out)
	}
	if fmt.Sprint(ids) != "[sensor.dash_only]" {
		t.Errorf("ids sent = %q", ids)
	}

	withRefFlag(t, &flagJSON)
	buf.Reset()
	if err := runRefScan(context.Background(), &buf, "sensor.dash_only"); err != nil {
		t.Fatalf("--json refused over a ruled-out file: %v", err)
	}
	var rows []map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rows); err != nil || len(rows) != 1 {
		t.Errorf("--json is not the bare array of the one hit: %v\n%s", err, buf.String())
	}
}

// TestRefReplaceRowsNameARuledOutFile — `ref replace` sends the old value as
// `ids`; a ruled-out file does not refuse the preview and is a row of the plan,
// status `unread: <reason>; text does not contain <old>`.
func TestRefReplaceRowsNameARuledOutFile(t *testing.T) {
	var bodies []map[string]any
	companionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"dry_run","changes":[
			{"location":"automations.yaml","path":"[0].trigger[0].entity_id","before":"sensor.old","after":"sensor.new"}],
			"skipped":[{"location":"esphome/bad.yaml","reason":"unparseable","mentions":false}]}`)
	}))
	t.Cleanup(companionSrv.Close)
	ts := startCmdServer(t, map[string]any{
		"lovelace/dashboards/list": []any{},
		"lovelace/config":          map[string]any{"views": []any{}},
	}, nil)
	writeRefEnv(t, ts.dir, ts.srv.URL, companionSrv.URL)
	withFlagDir(t, ts.dir)
	withRefFlag(t, &flagJSON)

	var buf bytes.Buffer
	if err := refReplaceWithOptions(context.Background(), &buf, "sensor.old", "sensor.new", false, false); err != nil {
		t.Fatalf("a ruled-out file refused the rename: %v\n%s", err, buf.String())
	}
	if len(bodies) == 0 || bodies[0]["ids"] != "sensor.old" {
		t.Errorf("ids sent = %v", bodies)
	}
	d, _ := decodeObject(t, buf.String())["details"].(map[string]any)
	if got := fmt.Sprint(d["rows"]); !strings.Contains(got,
		"[config esphome/bad.yaml  unread: unparseable; text does not contain sensor.old]") {
		t.Errorf("rows do not name the ruled-out file: %s", got)
	}
}

// TestEntRenameIgnoresARuledOutFile — `ent rename` asks both companion calls
// about the old id; a ruled-out file does not refuse, and the preview names it
// in `unread_without_id`.
func TestEntRenameIgnoresARuledOutFile(t *testing.T) {
	dir := entRenameStub(t, `{"target":"sensor.old","hits":[{"location":"automations.yaml",
		"path":"[0].trigger[0].entity_id","matched_value":"sensor.old"}],
		"skipped":[{"location":"esphome/bad.yaml","reason":"unparseable","mentions":false}]}`)
	withFlagDir(t, dir)
	withRefFlag(t, &flagJSON)

	var buf bytes.Buffer
	if err := runEntRename(context.Background(), &buf, "sensor.old", "sensor.new"); err != nil {
		t.Fatalf("a ruled-out file refused the rename: %v\n%s", err, buf.String())
	}
	d, _ := decodeObject(t, buf.String())["details"].(map[string]any)
	if got := d["unread_without_id"]; got != "esphome/bad.yaml unread (unparseable) but its text does not contain sensor.old" {
		t.Errorf("unread_without_id = %v\n%s", got, buf.String())
	}
}
