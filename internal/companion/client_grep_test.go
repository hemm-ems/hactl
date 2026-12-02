package companion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"

	"github.com/hemm-ems/hactl/internal/haapi"
)

// TestRefGrep pins the read-only grep route's request and decode: the term is
// sent verbatim, the two mode flags only when set, and every documented field
// reaches the struct — including `truncated`, which is decoded rather than
// inferred so a capped answer cannot read as a complete one.
func TestRefGrep(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/ref/grep" || r.Method != http.MethodGet {
			t.Errorf("request = %s %s, want GET /v1/ref/grep", r.Method, r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"term":"Küche","regex":true,"case_sensitive":true,
			"hits":[{"location":"scripts.yaml","path":"kueche_licht.alias","key":"alias","kind":"value","matched_value":"Küche Licht"}],
			"total":1500,"truncated":true,
			"sources":[{"location":"scripts.yaml","key_hits":3,"value_hits":1497}],
			"skipped":[{"location":"packages/x.yaml","reason":"unreadable"}]}`)
	}))
	defer srv.Close()

	r, err := New(srv.URL, "t").RefGrep(context.Background(), "Küche", true, true, nil, nil)
	if err != nil {
		t.Fatalf("RefGrep: %v", err)
	}
	if want := "case_sensitive=true&regex=true&term=K%C3%BCche"; gotQuery != want {
		t.Errorf("query = %q, want %q", gotQuery, want)
	}
	if !r.Truncated || r.Total != 1500 || len(r.Hits) != 1 || r.Hits[0].Kind != GrepKindValue ||
		r.Hits[0].MatchedValue != "Küche Licht" || r.Sources[0].KeyHits != 3 || len(r.Skipped) != 1 {
		t.Errorf("decoded %+v", r)
	}

	if _, err := New(srv.URL, "t").RefGrep(context.Background(), "licht", false, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if want := "term=licht"; gotQuery != want {
		t.Errorf("default mode query = %q, want %q (no mode flags sent)", gotQuery, want)
	}
}

// TestRefGrepRefusalIsATypedStatus: the companion refuses a term or pattern
// with 400, and `grep` ends the command on exactly that status — so the client
// must surface it typed, and must not retry it (it would be refused again).
func TestRefGrepRefusalIsATypedStatus(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		http.Error(w, `{"error":"Invalid regex: missing )"}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	_, err := New(srv.URL, "t").RefGrep(context.Background(), "a(", true, false, nil, nil)
	if status, ok := haapi.HTTPStatus(err); !ok || status != http.StatusBadRequest {
		t.Fatalf("want a typed 400, got %v", err)
	}
	var se *haapi.HTTPStatusError
	if !errors.As(err, &se) || se.Path != "/v1/ref/grep" {
		t.Errorf("the error must name the route: %v", err)
	}
	if calls != 1 {
		t.Errorf("a 400 was sent %d times; it must not be retried", calls)
	}
}

// TestRefSourcesOnTheWire is D-263's wire half: nil sends no `sources` at all
// (the route default and the pre-sources answer, byte for byte, which
// policyConfigGrep and the delete checks rely on), RefSourcesAll sends the
// comma-separated list as a query parameter on scan and grep and as a JSON
// string on replace, and every new field of the answer is decoded.
func TestRefSourcesOnTheWire(t *testing.T) {
	var queries []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/ref/scan", "/v1/ref/grep":
			queries = append(queries, r.URL.Query().Get("sources")+"|"+strconv.FormatBool(r.URL.Query().Has("sources")))
			_, _ = fmt.Fprint(w, `{"target":"sensor.x","term":"x","hits":[
				{"location":"config_entry:01E","path":"options.entity_id","matched_value":"sensor.x","key":"entity_id","kind":"value",
				 "source":"entries","entry_id":"01E","domain":"min_max","title":"Avg"}],
				"total":1,"truncated":false,"sources":[{"source":"entries","location":"config_entry:01E","key_hits":0,"value_hits":1}],
				"searched":[{"source":"config","files":3,"present":true},{"source":"esphome","files":0,"present":false},
				            {"source":"entries","entries":7,"present":true,"scope":"all"}]}`)
		case "/v1/ref/replace":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			bodies = append(bodies, body)
			_, _ = fmt.Fprint(w, `{"status":"dry_run","changes":[],
				"searched":[{"source":"config","files":3,"present":true}],
				"unwritable":[{"source":"esphome","location":"esphome/n.yaml","path":"sensor[0].entity_id",
				               "before":"sensor.x","after":"sensor.y","reason":"esphome (reflash needed)"}]}`)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "t")
	ctx := context.Background()

	for _, sources := range []RefSources{nil, RefSourcesAll} {
		scan, err := c.RefScan(ctx, "sensor.x", sources, nil)
		if err != nil {
			t.Fatal(err)
		}
		grep, err := c.RefGrep(ctx, "x", false, false, sources, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.RefReplace(ctx, "sensor.x", "sensor.y", true, sources, nil); err != nil {
			t.Fatal(err)
		}
		if h := scan.Hits[0]; h.Source != RefSourceEntries || h.EntryID != "01E" || h.Domain != "min_max" || h.Title != "Avg" {
			t.Errorf("scan hit decoded %+v", h)
		}
		if len(scan.Searched) != 3 || scan.Searched[2].Count() != 7 || scan.Searched[2].Scope != SearchedScopeAll ||
			scan.Searched[1].Present {
			t.Errorf("searched decoded %+v", scan.Searched)
		}
		if grep.Sources[0].Source != RefSourceEntries || grep.Hits[0].EntryID != "01E" {
			t.Errorf("grep decoded %+v", grep)
		}
	}
	if want := []string{"|false", "|false", "config,esphome,entries|true", "config,esphome,entries|true"}; !slices.Equal(queries, want) {
		t.Errorf("sources sent %q, want %q", queries, want)
	}
	if _, has := bodies[0]["sources"]; has {
		t.Errorf("nil sources put `sources` in the replace body: %v", bodies[0])
	}
	if got := bodies[1]["sources"]; got != "config,esphome,entries" {
		t.Errorf("replace body sources = %v, want the comma-separated string", got)
	}

	r, err := c.RefReplace(ctx, "sensor.x", "sensor.y", true, RefSourcesAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Unwritable) != 1 || r.Unwritable[0].Reason != "esphome (reflash needed)" || r.Unwritable[0].Source != RefSourceESPHome {
		t.Errorf("unwritable decoded %+v", r.Unwritable)
	}
}

// TestRefClientsSendIDs — D-347: the three routes that take `ids` get them as
// one comma-separated value (query for scan and grep, body for replace), and
// nil sends nothing at all, so the request is the one before the field.
// `skipped[].mentions` decodes to false, true or nil (absent: unknown).
func TestRefClientsSendIDs(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/ref/replace":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			ids, has := body["ids"]
			sent = append(sent, fmt.Sprintf("replace %v %v", has, ids))
		default:
			q := r.URL.Query()
			sent = append(sent, fmt.Sprintf("%s %v %s", r.URL.Path, q.Has("ids"), q.Get("ids")))
		}
		_, _ = fmt.Fprint(w, `{"target":"sensor.a","term":"x","status":"dry_run","changes":[],"hits":[],"total":0,"skipped":[
			{"location":"esphome/a.yaml","reason":"unparseable","mentions":false},
			{"location":"esphome/b.yaml","reason":"unparseable","mentions":true},
			{"location":"secrets.yaml","reason":"unreadable"}]}`)
	}))
	defer srv.Close()
	c := New(srv.URL, "t")
	ctx := context.Background()

	for _, ids := range [][]string{nil, {"sensor.a", "sensor.b"}} {
		scan, err := c.RefScan(ctx, "sensor.a", nil, ids)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.RefGrep(ctx, "x", false, false, nil, ids); err != nil {
			t.Fatal(err)
		}
		if _, err := c.RefReplace(ctx, "sensor.a", "sensor.c", true, nil, ids); err != nil {
			t.Fatal(err)
		}
		sk := scan.Skipped
		if len(sk) != 3 || !sk[0].RuledOut() || sk[1].RuledOut() || sk[2].RuledOut() || sk[2].Mentions != nil {
			t.Errorf("mentions decoded %+v", sk)
		}
	}
	want := []string{
		"/v1/ref/scan false ", "/v1/ref/grep false ", "replace false <nil>",
		"/v1/ref/scan true sensor.a,sensor.b", "/v1/ref/grep true sensor.a,sensor.b", "replace true sensor.a,sensor.b",
	}
	if !slices.Equal(sent, want) {
		t.Errorf("sent %q\nwant %q", sent, want)
	}
}
