package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/degeneracy"
	"github.com/hemm-ems/hactl/internal/format"
	"github.com/hemm-ems/hactl/internal/haapi"
)

var flagIssuesAll bool

var issuesCmd = &cobra.Command{
	Use:   "issues",
	Args:  takesNone(),
	Short: "Show active HA issues and repairs",
	Long: "Display currently active Home Assistant issues from the repairs integration " +
		"(all severities, including WARNING). Ignored issues are hidden unless --all is given.",
	RunE: func(cmd *cobra.Command, args []string) error {
		return runIssues(cmd.Context(), cmd.OutOrStdout())
	},
}

func init() {
	issuesFixCmd.Flags().StringArray("option", nil, "choose this option of the fix's menu, by its id (repeat for a further menu)")
	issuesFixCmd.Flags().String("data", "", "JSON object with the values of the fix's form")
	issuesFixCmd.Flags().Bool("confirm", false, "actually run the fix (default is dry-run)")
	issuesIgnoreCmd.Flags().Bool("clear", false, "show an ignored issue again")
	issuesIgnoreCmd.Flags().Bool("confirm", false, "actually ignore the issue (default is dry-run)")
	issuesCmd.AddCommand(issuesFixCmd, issuesIgnoreCmd)
	issuesCmd.Flags().BoolVar(&flagIssuesAll, "all", false, "include ignored (dismissed) issues")
	rootCmd.AddCommand(issuesCmd)
}

// haIssue holds one repair issue from the HA repairs/list_issues WS API.
type haIssue struct {
	Domain            string `json:"domain"`
	IssueID           string `json:"issue_id"`
	Severity          string `json:"severity"`
	TranslateKey      string `json:"translation_key"`
	IsFixable         bool   `json:"is_fixable"`
	Ignored           bool   `json:"ignored"`
	BreaksInHAVersion string `json:"breaks_in_ha_version"`
	// Placeholders fill the issue's translated texts; null on most issues.
	Placeholders map[string]any `json:"translation_placeholders"`
}

// issuesResponse wraps the issues list from the HA repairs API.
type issuesResponse struct {
	Issues []haIssue `json:"issues"`
}

// listIssues reads the issue registry. It is only exposed over the WebSocket
// API (repairs/list_issues); there is no REST list endpoint. The handler
// returns active issues of every severity, so WARNING-level domain repairs
// show up here alongside ERROR ones.
func listIssues(ctx context.Context, ws *haapi.WSClient) ([]haIssue, error) {
	data, err := ws.ListIssues(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching issues: %w", err)
	}
	var resp issuesResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("parsing issues: %w", err)
	}
	if err := degeneracy.Check("repairs/list_issues", &resp); err != nil {
		return nil, err
	}
	return resp.Issues, nil
}

func runIssues(ctx context.Context, w io.Writer) error {
	cfg, err := sessionOf(ctx).Config()
	if err != nil {
		return err
	}

	ws := haapi.NewWSClient(cfg.URL, cfg.Token)
	if connErr := ws.Connect(ctx); connErr != nil {
		return fmt.Errorf("connecting for issues: %w", connErr)
	}
	issues, err := listIssues(ctx, ws)
	_ = ws.Close()
	if err != nil {
		return err
	}

	// didFilter records whether the default (ignored-hidden) view actually
	// dropped any rows, so the --all hint is shown only when it would reveal
	// something — not on every empty result.
	didFilter := false
	if !flagIssuesAll {
		kept := issues[:0:0]
		for _, issue := range issues {
			if !issue.Ignored {
				kept = append(kept, issue)
			}
		}
		didFilter = len(kept) < len(issues)
		issues = kept
	}

	if len(issues) == 0 {
		if didFilter {
			return emitEmptyList(w, "no active issues (use --all to include ignored)")
		}
		return emitEmptyList(w, "no active issues")
	}

	tbl := &format.Table{
		Headers: []string{"domain", "issue_id", "severity", "fixable", "ignored", "breaks_in"},
		Rows:    make([][]string, len(issues)),
	}
	for i, issue := range issues {
		tbl.Rows[i] = []string{
			issue.Domain,
			issue.IssueID,
			issue.Severity,
			yesNo(issue.IsFixable),
			yesNo(issue.Ignored),
			issue.BreaksInHAVersion,
		}
		// yesNo is a rendering, and "yes"/"no" is not what a boolean looks like
		// to a machine — see its doc comment.
		tbl.SetMachine(i, "fixable", issue.IsFixable)
		tbl.SetMachine(i, "ignored", issue.Ignored)
	}

	return tbl.Render(w, format.RenderOpts{
		Top:     topRows(),
		Full:    flagFull,
		JSON:    flagJSON,
		Compact: true,
	})
}

// yesNo renders a bool for a person.
//
// A cell it fills is a HUMAN rendering, so a table that reaches --json must
// pair it with format.Table.SetMachine carrying the bool itself. "yes" and
// "no" are both non-empty strings: a consumer writing `if row["fixable"]` —
// the obvious thing to write — reads every issue as fixable. That is the same
// defect as finding #22 one column over, and the reason this note lives on the
// renderer rather than at one call site.
func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// dashIfEmpty renders an empty string as "-" for compact table cells.
//
// Same rule as yesNo, and this is the function finding #22 was filed against:
// `config entries --json` reported `disabled_by: "-"` for all 212 entries that
// were not disabled, while `config show --json` reported `""` for the same
// field on the same entry. A machine asking `if entry["disabled_by"]` gets
// "every entry is disabled" from one command and the truth from its sibling.
// A cell built here needs SetMachine with the underlying value.
func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
