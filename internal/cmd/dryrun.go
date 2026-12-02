package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"strings"
)

// ---------------------------------------------------------------------------
// The shared shape of a dry-run preview.
//
// Every write command in hactl is dry-run by default (H-2), and each one used
// to hand-roll its own preview: its own field order, its own column padding,
// and — because the text was assembled with Fprintf — no answer at all under
// --json, which was a silent no-op on nearly every preview. An agent that
// asks for JSON and gets prose has no way to tell a plan from an error.
//
// dryRunPlan gives all of them one shape. The text form is what it always
// was; the JSON form is the same content as a machine object, so a preview
// now honours --json like every other command (H-10).
// ---------------------------------------------------------------------------

// dryRunPlan is a preview of a write that has not happened.
type dryRunPlan struct {
	details map[string]any
	action  string
	hint    string
	keys    []string // insertion order, for the text form
	body    []string // text-only lines after the details (a diff); the JSON form carries the same in details
	// jsonOnly are details the JSON form carries and the text form does not
	// print as a `key: value` line — the text says the same in body.
	jsonOnly map[string]any
}

// dryRun starts a preview. action completes the sentence "would …", e.g.
// dryRun("delete script") renders as "dry-run: would delete script".
func dryRun(action string) *dryRunPlan {
	return &dryRunPlan{
		action:  action,
		hint:    "use --confirm to apply",
		details: map[string]any{},
	}
}

// with adds one detail line. Values keep their Go type, so numbers and
// booleans stay numbers and booleans in the JSON form.
func (p *dryRunPlan) with(key string, value any) *dryRunPlan {
	if _, seen := p.details[key]; !seen {
		p.keys = append(p.keys, key)
	}
	p.details[key] = value
	return p
}

// withIf adds a detail line only when cond holds — for optional flags that
// should not show up as empty strings.
func (p *dryRunPlan) withIf(cond bool, key string, value any) *dryRunPlan {
	if cond {
		return p.with(key, value)
	}
	return p
}

// withBody adds text lines printed after the details and before the hint —
// a preview's diff. They are text only: a command that adds a body puts the
// same content in a detail for the JSON form. The hint is kept past the
// token cap, so a capped diff still ends by saying how to apply it.
func (p *dryRunPlan) withBody(lines []string) *dryRunPlan {
	p.body = append(p.body, lines...)
	return p
}

// withJSONOnly adds a detail to the JSON form alone, for content the text
// form renders as body lines instead.
func (p *dryRunPlan) withJSONOnly(key string, value any) *dryRunPlan {
	if p.jsonOnly == nil {
		p.jsonOnly = map[string]any{}
	}
	p.jsonOnly[key] = value
	return p
}

// withHint replaces the closing line for commands where --confirm does
// something other than "apply" (e.g. "use --confirm to start").
func (p *dryRunPlan) withHint(hint string) *dryRunPlan {
	p.hint = hint
	return p
}

// dryRunJSON is the machine form. `dry_run` is always true and stated
// explicitly: a caller must be able to tell a plan from a result by looking
// at the object, not by remembering which flags it passed.
type dryRunJSON struct {
	Details map[string]any `json:"details"`
	Action  string         `json:"action"`
	Hint    string         `json:"hint"`
	DryRun  bool           `json:"dry_run"`
	// Experimental marks the answer of a command of D-355.
	Experimental bool `json:"experimental,omitempty"`
}

// render writes the preview as text, or as JSON under --json.
func (p *dryRunPlan) render(w io.Writer) error {
	if flagJSON {
		details := p.details
		if len(p.jsonOnly) > 0 {
			details = make(map[string]any, len(p.details)+len(p.jsonOnly))
			maps.Copy(details, p.details)
			maps.Copy(details, p.jsonOnly)
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(dryRunJSON{
			DryRun:       true,
			Action:       p.action,
			Details:      details,
			Hint:         p.hint,
			Experimental: experimentalRun,
		})
	}

	var b strings.Builder
	b.WriteString("dry-run: would " + p.action + "\n")
	width := 0
	var policyNote *planPolicyNote
	for _, k := range p.keys {
		if n, ok := p.details[k].(planPolicyNote); ok && k == "policy" {
			policyNote = &n
			continue
		}
		if len(k) > width {
			width = len(k)
		}
	}
	for _, k := range p.keys {
		if policyNote != nil && k == "policy" {
			continue
		}
		// A nil detail is how a plan says "this becomes nothing" — `set-area
		// --clear` sets new_area to nil so that --json renders the null a
		// machine needs. %v spells that `<nil>`, which is Go's word for it and
		// not anyone else's, so the human line says it in words while the JSON
		// keeps the null. Handled once here rather than at each call site: the
		// next plan with a nil detail gets it right without knowing to.
		value := p.details[k]
		if value == nil {
			value = "(none)"
		}
		_, _ = fmt.Fprintf(&b, "  %-*s %v\n", width+1, k+":", value)
	}
	// An allowed plan's note is its own line, last and never padded to the
	// details' column: the manual promises the literal
	// `policy: <n> checked, allowed (profile <p>)` (D-70).
	if policyNote != nil {
		_, _ = fmt.Fprintf(&b, "  policy: %v\n", *policyNote)
	}
	for _, line := range p.body {
		b.WriteString(line + "\n")
	}
	if len(p.body) > 0 {
		keepPastCap(p.hint)
	}
	b.WriteString(p.hint + "\n")
	_, err := io.WriteString(w, b.String())
	return err
}
