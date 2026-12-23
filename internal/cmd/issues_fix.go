package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/haapi"
	"github.com/hemm-ems/hactl/internal/policy"
	"github.com/hemm-ems/hactl/internal/policy/enforce"
	"github.com/hemm-ems/hactl/internal/resolve"
)

var issuesFixCmd = &cobra.Command{
	Use:   "fix <issue_id>",
	Short: "Run the fix Home Assistant offers for a repair issue (dry-run by default)",
	Long: "Run a repair issue's fix from start to end: confirm its form, or take the menu option given with --option. " +
		"<issue_id> is the id 'issues' prints, or <domain>/<issue_id>. Dry-run by default: shows Home Assistant's own " +
		"description of the fix and its options without starting it; use --confirm to run it. What a fix changes is up " +
		"to the integration: it can remove config entries or restart Home Assistant.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		options, err := cmd.Flags().GetStringArray("option")
		if err != nil {
			return err
		}
		data, err := cmd.Flags().GetString("data")
		if err != nil {
			return err
		}
		confirm, err := cmd.Flags().GetBool("confirm")
		if err != nil {
			return err
		}
		return runIssuesFix(cmd.Context(), cmd.OutOrStdout(), repairRequest{ref: args[0], options: options, data: data}, confirm)
	},
}

var issuesIgnoreCmd = &cobra.Command{
	Use:   "ignore <issue_id>",
	Short: "Ignore a repair issue, or show it again with --clear (dry-run by default)",
	Long: "Ignore a repair issue, fixable or not: Home Assistant hides it and nothing is repaired. --clear shows an " +
		"ignored issue again. <issue_id> is the id 'issues' prints ('issues --all' for ignored ones), or " +
		"<domain>/<issue_id>. Dry-run by default; use --confirm to apply.",
	Args: takes(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		undo, err := cmd.Flags().GetBool("clear")
		if err != nil {
			return err
		}
		confirm, err := cmd.Flags().GetBool("confirm")
		if err != nil {
			return err
		}
		return runIssuesIgnore(cmd.Context(), cmd.OutOrStdout(), args[0], !undo, confirm)
	},
}

// repairRequest is what the command line says about one fix.
type repairRequest struct {
	ref     string
	options []string
	data    string
}

// repairsPlan is a repair write's plan: edit system:repairs. What a fix
// changes is the integration's own and cannot be listed before it runs, so
// the check names the act (D-406).
func repairsPlan(action string) *writePlan {
	return newWritePlan(action).add(policy.Edit, policy.KindSystem, "repairs", "")
}

// resolveIssue finds the one issue ref names: its issue_id, or
// <domain>/<issue_id> — Home Assistant keys an issue by both, so an id alone
// can name two.
func resolveIssue(issues []haIssue, ref string) (haIssue, error) {
	var hits []haIssue
	cands := make([]resolve.Ref, 0, len(issues))
	for _, i := range issues {
		full := i.Domain + "/" + i.IssueID
		if ref == full {
			return i, nil
		}
		if ref == i.IssueID {
			hits = append(hits, i)
		}
		cands = append(cands, resolve.Ref{Key: i.IssueID})
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return haIssue{}, resolve.Resolution{
			Kind: resolve.Kind{Noun: "repair issue", Compared: "issue_ids and <domain>/<issue_id>", ListHint: "hactl issues --all"},
			Ref:  ref, Cands: cands,
		}.NotFound(nil)
	}
	labels := make([]string, len(hits))
	for n, i := range hits {
		labels[n] = i.Domain + "/" + i.IssueID
	}
	return haIssue{}, resolve.AmbiguousRef("repair issue", ref, labels)
}

// issueTexts are Home Assistant's own words for one issue: the only place
// that says what a fix does and which options it has before it is started.
type issueTexts struct {
	texts        map[string]string // keys below component.<domain>.issues.<translation_key>.
	placeholders map[string]any
}

func newIssueTexts(resources map[string]string, issue haIssue) issueTexts {
	prefix := "component." + issue.Domain + ".issues." + issue.TranslateKey + "."
	t := issueTexts{texts: map[string]string{}, placeholders: issue.Placeholders}
	for _, k := range sortedKeys(resources) {
		if rest, ok := strings.CutPrefix(k, prefix); ok {
			t.texts[rest] = resources[k]
		}
	}
	return t
}

// with returns the texts filled with a flow step's own placeholders as well.
func (t issueTexts) with(placeholders map[string]any) issueTexts {
	merged := map[string]any{}
	for _, m := range []map[string]any{t.placeholders, placeholders} {
		for _, k := range sortedKeys(m) {
			merged[k] = m[k]
		}
	}
	return issueTexts{texts: t.texts, placeholders: merged}
}

// get is the text under key with its {placeholders} filled, "" when there is
// none. One Home Assistant sends only while the fix runs stays as it is.
func (t issueTexts) get(key string) string {
	pairs := make([]string, 0, 2*len(t.placeholders))
	for _, k := range sortedKeys(t.placeholders) {
		pairs = append(pairs, "{"+k+"}", fmt.Sprint(t.placeholders[k]))
	}
	return strings.NewReplacer(pairs...).Replace(t.texts[key])
}

const (
	menuOptionsKey = ".menu_options."
	fixStepPrefix  = "fix_flow.step."
)

// repairOption is one choice of a fix's menu.
type repairOption struct {
	ID    string
	Label string
}

// menu lists the options the texts name for a step, sorted by id.
func (t issueTexts) menu(step string) []repairOption {
	var out []repairOption
	prefix := fixStepPrefix + step + menuOptionsKey
	for _, k := range sortedKeys(t.texts) {
		if id, ok := strings.CutPrefix(k, prefix); ok {
			out = append(out, repairOption{ID: id, Label: t.get(k)})
		}
	}
	return out
}

// steps lists the steps the texts describe, init first.
func (t issueTexts) steps() []string {
	var out []string
	for _, k := range sortedKeys(t.texts) {
		rest, ok := strings.CutPrefix(k, fixStepPrefix)
		if !ok {
			continue
		}
		if id, _, _ := strings.Cut(rest, "."); !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int {
		switch {
		case a == initStep && b != initStep:
			return -1
		case b == initStep && a != initStep:
			return 1
		}
		return 0
	})
	return out
}

// initStep is the step every fix flow starts with.
const initStep = "init"

// offers reports whether any menu the texts describe has the option.
func (t issueTexts) offers(option string) bool {
	return slices.ContainsFunc(t.steps(), func(step string) bool { return hasOption(t.menu(step), option) })
}

func hasOption(menu []repairOption, id string) bool {
	return slices.ContainsFunc(menu, func(o repairOption) bool { return o.ID == id })
}

func optionLines(menu []repairOption) string {
	var b strings.Builder
	for _, o := range menu {
		b.WriteString("\n  --option " + o.ID)
		if o.Label != "" && o.Label != o.ID {
			b.WriteString("  (" + o.Label + ")")
		}
	}
	return b.String()
}

// choiceError refuses a menu nobody chose from: hactl never picks an option,
// because choosing one can be the write itself (D-406).
func choiceError(issue haIssue, texts issueTexts, step string, menu []repairOption, given string) error {
	msg := fmt.Sprintf("the fix of %q asks for a choice", issue.IssueID)
	if given != "" {
		msg = fmt.Sprintf("the fix of %q has no option %q", issue.IssueID, given)
	}
	if text := texts.get(fixStepPrefix + step + ".description"); text != "" {
		msg += "\n" + text
	}
	return fmt.Errorf("%s\npass one of:%s", msg, optionLines(menu))
}

// checkRepairOptions refuses, before anything is started, what the texts
// already show cannot work: a first menu without a valid --option, and an
// --option no menu has.
func checkRepairOptions(issue haIssue, texts issueTexts, options []string) error {
	if menu := texts.menu(initStep); len(menu) > 0 {
		if len(options) == 0 {
			return choiceError(issue, texts, initStep, menu, "")
		}
		if !hasOption(menu, options[0]) {
			return choiceError(issue, texts, initStep, menu, options[0])
		}
	}
	if len(texts.steps()) == 0 {
		return nil // the integration ships no texts: only the running fix can tell
	}
	for _, o := range options {
		if !texts.offers(o) {
			return fmt.Errorf("the fix of %q has no option %q", issue.IssueID, o)
		}
	}
	return nil
}

// values reads --data; nil when the flag was not given.
func (q repairRequest) values() (map[string]any, error) {
	if q.data == "" {
		return nil, nil //nolint:nilnil // no --data given, which differs from an empty object
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(q.data), &data); err != nil {
		return nil, fmt.Errorf("invalid --data JSON: %w", err)
	}
	if data == nil {
		return nil, errors.New("invalid --data JSON: want an object")
	}
	return data, nil
}

func runIssuesFix(ctx context.Context, w io.Writer, req repairRequest, flagConfirm bool) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}
	data, err := req.values()
	if err != nil {
		return err
	}
	const action = "fix repair issue"
	note, err := checkWritePlan(ctx, w, !flagConfirm, repairsPlan(action))
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting for issues: %w", connErr)
	}
	defer func() { _ = ws.Close() }()
	issues, err := listIssues(ctx, ws)
	if err != nil {
		return err
	}
	issue, err := resolveIssue(issues, req.ref)
	if err != nil {
		return err
	}
	resources, err := ws.IssueTranslations(ctx, issue.Domain)
	if err != nil {
		return fmt.Errorf("fetching the texts of the issue: %w", err)
	}
	texts := newIssueTexts(resources, issue)
	if !issue.IsFixable {
		return notFixableError(issue, texts)
	}
	if err = checkRepairOptions(issue, texts, req.options); err != nil {
		return err
	}

	if !flagConfirm {
		return repairPreview(action, issue, texts, req).withPolicy(note).render(w)
	}

	run := &repairRun{
		client: sessionOf(ctx).restFor(cfg), issue: issue, texts: texts,
		options: slices.Clone(req.options), data: data,
	}
	end, err := run.walk(ctx)
	if err != nil {
		return err
	}
	res := done(action).with("domain", issue.Domain).with("issue_id", issue.IssueID).
		withIf(len(req.options) > 0, "fix_options", req.options)
	if end.Type == flowCreateEntry {
		res.with("outcome", "fixed").text("fixed %s/%s", issue.Domain, issue.IssueID)
		run.notes(res, end)
		return res.render(w)
	}
	return renderRepairAbort(ctx, w, ws, res, run, end)
}

// notFixableError says what the issue is, which is all there is to act on.
func notFixableError(issue haIssue, texts issueTexts) error {
	msg := fmt.Sprintf("Home Assistant offers no fix for %q", issue.IssueID)
	if s := texts.get("title"); s != "" {
		msg += ": " + s
	}
	if s := texts.get("description"); s != "" {
		msg += "\n" + s
	}
	return errors.New(msg + "\nto hide it: hactl issues ignore " + issue.Domain + "/" + issue.IssueID)
}

// repairPreview describes the fix in Home Assistant's words. It starts no
// flow: starting one runs the integration's first step, which may write.
func repairPreview(action string, issue haIssue, texts issueTexts, req repairRequest) *dryRunPlan {
	p := dryRun(action).
		with("domain", issue.Domain).
		with("issue_id", issue.IssueID).
		withIf(texts.get("title") != "", "title", texts.get("title")).
		withIf(len(req.options) > 0, "fix_options", req.options).
		withIf(req.data != "", "data", req.data).
		withHint("use --confirm to run the fix")

	steps := texts.steps()
	if len(steps) == 0 {
		const none = "the integration does not say what its fix does"
		return p.withJSONOnly("description", none).withBody([]string{none})
	}
	// With an option chosen, its own step is the one that says what happens;
	// an option without a step of its own is described by the menu.
	if len(req.options) > 0 {
		var chosen []string
		for _, o := range req.options {
			if texts.get(fixStepPrefix+o+".description") != "" {
				chosen = append(chosen, o)
			}
		}
		if len(chosen) > 0 {
			steps = chosen
		}
	}
	var descriptions, body []string
	for _, s := range steps {
		if d := texts.get(fixStepPrefix + s + ".description"); d != "" {
			descriptions = append(descriptions, d)
			body = append(body, "", d)
		}
	}
	for _, s := range texts.steps() {
		for _, o := range texts.menu(s) {
			if slices.Contains(req.options, o.ID) {
				body = append(body, "", "option "+o.ID+": "+o.Label)
			}
		}
	}
	return p.withJSONOnly("description", strings.Join(descriptions, "\n\n")).withBody(append(body, ""))
}

const (
	flowForm        = "form"
	flowMenu        = "menu"
	flowCreateEntry = "create_entry"
	flowAbort       = "abort"
	// maxRepairSteps ends a fix that never does.
	maxRepairSteps = 20
)

// repairRun walks one fix flow.
type repairRun struct {
	client  *haapi.Client
	issue   haIssue
	texts   issueTexts
	options []string       // --option values not used yet
	data    map[string]any // --data, nil once submitted
}

// walk starts the flow and answers its steps until Home Assistant ends it, and
// returns that end (create_entry or abort). A step it cannot answer from the
// command line aborts the flow and is an error.
func (r *repairRun) walk(ctx context.Context) (*haapi.FlowResult, error) {
	raw, err := r.client.StartRepairFlow(ctx, r.issue.Domain, r.issue.IssueID)
	if err != nil {
		return nil, r.requestError("starting the fix", err)
	}
	flowID, submitted := "", "" // submitted: the form step answered last
	for range maxRepairSteps {
		flow, err := haapi.ParseFlowResult(raw)
		if err != nil {
			return nil, err
		}
		if flow.Type == flowCreateEntry || flow.Type == flowAbort {
			return flow, nil
		}
		answer, err := r.answer(flow, submitted)
		if err != nil {
			return nil, r.giveUp(ctx, flow.FlowID, err)
		}
		submitted = ""
		if flow.Type == flowForm {
			submitted = flow.StepID
		}
		if raw, err = r.client.StepRepairFlow(ctx, flow.FlowID, answer); err != nil {
			err = r.requestError(fmt.Sprintf("submitting step %q", flow.StepID), err)
			if _, refused := haapi.HTTPStatus(err); refused {
				return nil, r.giveUp(ctx, flow.FlowID, err)
			}
			return nil, err
		}
		flowID = flow.FlowID
	}
	return nil, r.giveUp(ctx, flowID, fmt.Errorf("the fix of %q did not end after %d steps; run it in Home Assistant under Settings > Repairs", r.issue.IssueID, maxRepairSteps))
}

// answer is what the command line says to one step.
func (r *repairRun) answer(flow *haapi.FlowResult, submitted string) (map[string]any, error) {
	texts := r.texts.with(flow.Placeholders)
	switch flow.Type {
	case flowMenu:
		menu := make([]repairOption, len(flow.MenuOptions))
		for i, o := range flow.MenuOptions {
			label := texts.get(fixStepPrefix + flow.StepID + menuOptionsKey + o.ID)
			if label == "" {
				label = o.Label
			}
			menu[i] = repairOption{ID: o.ID, Label: label}
		}
		if len(r.options) == 0 {
			return nil, choiceError(r.issue, texts, flow.StepID, menu, "")
		}
		option := r.options[0]
		if !hasOption(menu, option) {
			return nil, choiceError(r.issue, texts, flow.StepID, menu, option)
		}
		r.options = r.options[1:]
		return map[string]any{"next_step_id": option}, nil
	case flowForm:
		return r.formAnswer(flow, texts, submitted)
	default:
		return nil, fmt.Errorf("the fix of %q needs a step hactl cannot do (%s); run it in Home Assistant under Settings > Repairs", r.issue.IssueID, flow.Type)
	}
}

func (r *repairRun) formAnswer(flow *haapi.FlowResult, texts issueTexts, submitted string) (map[string]any, error) {
	if len(flow.Errors) > 0 || submitted == flow.StepID {
		msgs := make([]string, 0, len(flow.Errors))
		for _, field := range sortedKeys(flow.Errors) {
			msgs = append(msgs, field+": "+flow.Errors[field])
		}
		return nil, fmt.Errorf("Home Assistant did not accept step %q: %s", flow.StepID, strings.Join(msgs, "; ")) //nolint:staticcheck // a proper noun
	}
	// An --option no later menu can take means the caller expects another fix
	// than this one, so its form is not confirmed.
	if len(r.options) > 0 && !r.texts.offers(r.options[0]) {
		return nil, fmt.Errorf("the fix of %q asks for a confirmation, not for the option %q", r.issue.IssueID, r.options[0])
	}
	if len(flow.DataSchema) == 0 {
		return map[string]any{}, nil
	}
	if r.data == nil {
		var b strings.Builder
		if d := texts.get(fixStepPrefix + flow.StepID + ".description"); d != "" {
			b.WriteString(d + "\n")
		}
		if err := renderSchemaTable(&b, flow); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("the fix of %q asks for values at step %q; pass them with --data\n%s", r.issue.IssueID, flow.StepID, strings.TrimSpace(b.String()))
	}
	data := r.data
	r.data = nil
	return data, nil
}

// requestError explains a request Home Assistant did not carry out. Without an
// answer — or with a gateway's or a crash's 5xx — nobody knows whether the
// step ran: a fix may restart Home Assistant while it answers.
func (r *repairRun) requestError(doing string, err error) error {
	var denied *enforce.DeniedError
	if errors.As(err, &denied) {
		return err
	}
	if status, ok := haapi.HTTPStatus(err); ok && status < http.StatusInternalServerError {
		return fmt.Errorf("%s: %w", doing, err)
	}
	return fmt.Errorf("%s: no answer from Home Assistant, so whether the fix ran is unknown — check with 'hactl issues' before running it again: %w", doing, err)
}

// giveUp aborts the unfinished flow and returns why.
func (r *repairRun) giveUp(ctx context.Context, flowID string, why error) error {
	err := r.client.AbortRepairFlow(ctx, flowID)
	if status, ok := haapi.HTTPStatus(err); err != nil && (!ok || status != http.StatusNotFound) {
		return fmt.Errorf("%w\n(the started fix could not be cancelled: %w)", why, err)
	}
	return why
}

// notes names what the command line carried and the fix never asked for, and
// the flow the fix handed over to.
func (r *repairRun) notes(res *writeResult, end *haapi.FlowResult) {
	if next := nextFlowHint(end); next != "" {
		res.warn("%s", next)
	}
	if len(r.options) > 0 {
		res.warn("the fix never asked for --option %s", strings.Join(r.options, ", "))
	}
	if r.data != nil {
		res.warn("the fix never asked for --data")
	}
}

// nextFlowHint names the flow a fix handed over to, "" when it did not. Home
// Assistant sends it as [flow type, flow id].
func nextFlowHint(end *haapi.FlowResult) string {
	if len(end.NextFlow) != 2 {
		return ""
	}
	switch kind, id := end.NextFlow[0], end.NextFlow[1]; kind {
	case "config_flow":
		return "the fix continues in a config flow: hactl config flow-inspect " + id
	case "options_flow":
		return "the fix continues in an options flow: hactl config flow-inspect " + id + " --options"
	default:
		return "the fix continues in Home Assistant under Settings > Devices & services (" + kind + ")"
	}
}

// renderRepairAbort reports a flow Home Assistant ended without a repair.
// Whether that is what the caller chose is read from the registry: an "ignore"
// option ends exactly like a refusal (TestOracleRepairFlow).
func renderRepairAbort(ctx context.Context, w io.Writer, ws *haapi.WSClient, res *writeResult, run *repairRun, end *haapi.FlowResult) error {
	reason := run.texts.with(end.Placeholders).get("fix_flow.abort." + end.Reason)
	if reason == "" {
		reason = end.Reason
	}
	issue := run.issue
	issues, err := listIssues(ctx, ws)
	if err != nil {
		return fmt.Errorf("Home Assistant ended the fix (%s), and whether %q is still open could not be read: %w", reason, issue.IssueID, err) //nolint:staticcheck // a proper noun
	}
	i := slices.IndexFunc(issues, func(x haIssue) bool { return x.Domain == issue.Domain && x.IssueID == issue.IssueID })
	var outcome string
	switch {
	case i < 0:
		outcome = "closed"
	case issues[i].Ignored && !issue.Ignored:
		outcome = "ignored"
	default:
		if next := nextFlowHint(end); next != "" {
			reason += "\n" + next
		}
		return fmt.Errorf("not fixed, %q is still open: %s", issue.IssueID, reason)
	}
	res.with("outcome", outcome).with("reason", reason).
		text("%s %s/%s: %s", outcome, issue.Domain, issue.IssueID, reason)
	run.notes(res, end)
	return res.render(w)
}

func runIssuesIgnore(ctx context.Context, w io.Writer, ref string, ignore, flagConfirm bool) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}
	action, verb, state := "ignore repair issue", "ignored", "ignored"
	if !ignore {
		action, verb, state = "show repair issue again", "shown again:", "not ignored"
	}
	note, err := checkWritePlan(ctx, w, !flagConfirm, repairsPlan(action))
	if err != nil {
		return err
	}
	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting for issues: %w", connErr)
	}
	defer func() { _ = ws.Close() }()
	issues, err := listIssues(ctx, ws)
	if err != nil {
		return err
	}
	issue, err := resolveIssue(issues, ref)
	if err != nil {
		return err
	}
	if issue.Ignored == ignore {
		return done(action).asPreview(!flagConfirm).
			with("domain", issue.Domain).with("issue_id", issue.IssueID).with("ignored", ignore).
			text("nothing to do: %s/%s is %s", issue.Domain, issue.IssueID, state).
			render(w)
	}
	if !flagConfirm {
		return dryRun(action).
			with("domain", issue.Domain).
			with("issue_id", issue.IssueID).
			with("severity", issue.Severity).
			withPolicy(note).
			render(w)
	}
	if err := ws.IgnoreIssue(ctx, issue.Domain, issue.IssueID, ignore); err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	return done(action).
		with("domain", issue.Domain).with("issue_id", issue.IssueID).with("ignored", ignore).
		text("%s %s/%s", verb, issue.Domain, issue.IssueID).
		render(w)
}
