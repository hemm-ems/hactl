package cmd

import (
	"fmt"
	"strings"

	"github.com/hemm-ems/hactl/internal/companion"
)

// refSearchSources is what the user-facing search and rename commands — grep,
// ref scan, ref replace, ent rename — and the delete commands' reference
// search (searchEntityReferences, D-284) ask the companion to search (D-263):
// the include graph, the ESPHome node files and the options of config entries.
//
// One caller stays on the route default and must not use this:
// policyConfigGrep (D-186, its verdicts cannot move).
var refSearchSources = companion.RefSourcesAll

// olderCompanionNote is what an answer without `searched` adds: a companion
// older than the `sources` parameter ignores it and walks the include graph
// alone, and nothing in its answer says so.
const olderCompanionNote = "the companion does not report which sources it searched (an older version)"

// searchCoverage is what one search covered, in the words its header and its
// miss use. searched is the companion's own statement; nil when it made none
// (an older companion), and then the D-50 wording stands with olderCompanionNote.
type searchCoverage struct {
	searched   []companion.SearchedSource
	dashboards int
	// energy is the energy half's words for a search that reads it (ref scan,
	// D-285): "energy", "energy none" or "energy unread"; "" when the search
	// does not read it (grep).
	energy string
}

// reported reports whether the companion said what it searched.
func (c searchCoverage) reported() bool { return c.searched != nil }

// has reports whether source was among the sources searched.
func (c searchCoverage) has(source string) (companion.SearchedSource, bool) {
	for _, s := range c.searched {
		if s.Source == source {
			return s, true
		}
	}
	return companion.SearchedSource{}, false
}

// searchedWords is the scope a negative covers: "config 142 files · esphome 23
// files · entries 61 entries · dashboards 9", or the include-graph sentence
// for an older companion.
func (c searchCoverage) searchedWords() string {
	if !c.reported() {
		return searchedScope
	}
	parts := make([]string, 0, len(c.searched)+1)
	for _, s := range c.searched {
		parts = append(parts, searchedSourceWords(s))
	}
	parts = append(parts, fmt.Sprintf("dashboards %d", c.dashboards))
	if c.energy != "" {
		parts = append(parts, c.energy)
	}
	return strings.Join(parts, " · ")
}

// searchedSourceWords is one `searched` row in words.
func searchedSourceWords(s companion.SearchedSource) string {
	if s.Source == companion.RefSourceEntries {
		unit := "entries"
		if s.Scope == companion.SearchedScopeHelpers {
			unit = "helper entries"
		}
		if !s.Present {
			return "entries none (no .storage/core.config_entries)"
		}
		return fmt.Sprintf("entries %d %s", s.Count(), unit)
	}
	if !s.Present {
		if s.Source == companion.RefSourceESPHome {
			return "esphome none (no esphome/ directory)"
		}
		return s.Source + " none (no configuration.yaml)"
	}
	return fmt.Sprintf("%s %d files", s.Source, s.Count())
}

// notSearchedWords names what the negative does not cover. It is built from
// what was searched, so a source the companion did read is never listed as
// unread, and the blind spots inside a source it did read are (D-263 (c)).
func (c searchCoverage) notSearchedWords() string {
	if !c.reported() {
		return notSearchedScope + "; " + olderCompanionNote
	}
	var out []string
	if _, ok := c.has(companion.RefSourceESPHome); !ok {
		out = append(out, "esphome/")
	}
	entries, ok := c.has(companion.RefSourceEntries)
	switch {
	case !ok:
		out = append(out, "config-entry options (helpers made in the UI)")
	case entries.Scope == companion.SearchedScopeHelpers:
		out = append(out, "the options of config entries other than helpers")
	}
	out = append(out, "blueprints", "custom_components")
	if ok {
		out = append(out, "config-entry data and subentries (bayesian observations)")
	}
	out = append(out, "the registry and states")
	words := "not searched: " + strings.Join(out, ", ")
	if _, ok := c.has(companion.RefSourceESPHome); ok {
		words += "; an ESPHome id built by substitution (${name}_x) is not seen"
	}
	return words
}

// headerLine is the `searched:` line above a search's hits.
func (c searchCoverage) headerLine() string {
	if !c.reported() {
		line := "searched: " + searchedScope
		if c.energy != "" {
			line += " · " + c.energy
		}
		return line + " (" + notSearchedScope + "; " + olderCompanionNote + ")"
	}
	return "searched: " + c.searchedWords()
}

// hitLocationText is how a hit's location reads in a text table: an entry's
// location is its address, which says nothing to a reader, so the helper's
// domain and title follow it. --json keeps the bare location.
func hitLocationText(location string, e companion.EntryRef) string {
	if e.Source != companion.RefSourceEntries || (e.Domain == "" && e.Title == "") {
		return location
	}
	return fmt.Sprintf("%s (%s %q)", location, e.Domain, e.Title)
}

// unwritableFromScan turns the non-config hits of a widened scan into the rows
// ref replace would report for them, with the companion's reasons (C-19). It
// is what lets ent rename refuse before its registry write, from the scan it
// already runs.
func unwritableFromScan(hits []companion.RefScanHit, newVal string) []companion.UnwritableHit {
	var out []companion.UnwritableHit
	for _, h := range hits {
		switch h.Source {
		case companion.RefSourceESPHome:
			out = append(out, companion.UnwritableHit{Location: h.Location, Path: h.Path,
				Before: h.MatchedValue, After: newVal, Reason: "esphome (reflash needed)", Source: h.Source})
		case companion.RefSourceEntries:
			out = append(out, companion.UnwritableHit{Location: h.Location, Path: h.Path,
				Before: h.MatchedValue, After: newVal,
				Reason: fmt.Sprintf("config entry %s (use the options flow)", h.EntryID),
				Source: h.Source, EntryID: h.EntryID, Domain: h.Domain, Title: h.Title})
		}
	}
	return out
}

// refSourceEnergy is the source of a reference in the energy configuration,
// which hactl reads itself (D-285) — not a companion source.
const refSourceEnergy = "energy"

// energyUnwritableReason is why an energy reference is not renamed, in the
// words of the reader's next step (D-340): hactl never writes the energy
// configuration.
const energyUnwritableReason = "change it in the Energy dashboard"

// energyUnwritable turns `ref scan`'s energy rows into the rows a rename
// reports and does not write (D-340), as unwritableFromScan does for the
// companion's esphome and entries hits.
func energyUnwritable(rows []refRow, oldVal, newVal string) []companion.UnwritableHit {
	out := make([]companion.UnwritableHit, 0, len(rows))
	for _, r := range rows {
		out = append(out, companion.UnwritableHit{Location: r.location, Path: r.path,
			Before: oldVal, After: newVal, Reason: energyUnwritableReason, Source: refSourceEnergy})
	}
	return out
}

// unwritableHitText is one unwritable row as a refusal or a preview names it:
// `<location> at <path>: <reason>`, and an energy row the way the delete
// checks name it, `energy: <path> (<reason>)` (D-285, D-340).
func unwritableHitText(r companion.UnwritableHit) string {
	if r.Source == refSourceEnergy {
		return fmt.Sprintf("energy: %s (%s)", r.Path, r.Reason)
	}
	return fmt.Sprintf("%s at %s: %s", hitLocationText(r.Location, r.Ref()), r.Path, r.Reason)
}

// unwritableCounts is "esphome 1, entries 1": the unwritable rows per source.
func unwritableCounts(rows []companion.UnwritableHit) string {
	var esphome, entries, energy, other int
	for _, r := range rows {
		switch r.Source {
		case companion.RefSourceESPHome:
			esphome++
		case companion.RefSourceEntries:
			entries++
		case refSourceEnergy:
			energy++
		default:
			other++
		}
	}
	var parts []string
	if esphome > 0 {
		parts = append(parts, fmt.Sprintf("esphome %d", esphome))
	}
	if entries > 0 {
		parts = append(parts, fmt.Sprintf("entries %d", entries))
	}
	if energy > 0 {
		parts = append(parts, fmt.Sprintf("energy %d", energy))
	}
	if other > 0 {
		parts = append(parts, fmt.Sprintf("other %d", other))
	}
	return strings.Join(parts, ", ")
}

// unwritableRefusal is the refusal of a rename that found references it cannot
// write (D-263 (e)): YAML-mode dashboards (D-6), ESPHome node files and
// config-entry options (companion C-19). Each is named with its reason, since
// the reader's next step differs per reason. nil when there is nothing.
func unwritableRefusal(oldVal string, yamlN int, yamlLabels []string, rows []companion.UnwritableHit) error {
	if yamlN == 0 && len(rows) == 0 {
		return nil
	}
	if len(rows) == 0 {
		return yamlHitsError(yamlN, yamlLabels, oldVal)
	}
	parts := make([]string, 0, len(rows)+1)
	energy := ""
	for _, r := range rows {
		parts = append(parts, unwritableHitText(r))
		if r.Source == refSourceEnergy {
			energy = ", pick the new entity in the Energy dashboard's settings"
		}
	}
	if yamlN > 0 {
		parts = append(parts, fmt.Sprintf("%d in YAML-mode dashboard(s) %s: yaml-mode", yamlN, strings.Join(yamlLabels, ", ")))
	}
	return fmt.Errorf("%d reference(s) to %q sit where hactl does not write (%s); a confirmed rename would "+
		"leave them dangling, so nothing was renamed. Change them by hand — edit the ESPHome node and reflash "+
		"it, step through the helper's options flow (hactl config flow-start --options <entry_id>), edit a YAML-mode "+
		"dashboard's file%s — or re-run with --allow-partial to rename everywhere else",
		len(rows)+yamlN, oldVal, strings.Join(parts, "; "), energy)
}
