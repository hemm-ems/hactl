package cmd

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// ---------------------------------------------------------------------------
// Deprecated spellings (D-379).
//
// A renamed command or flag keeps its old spelling for one release. The old
// spelling runs the new one's code with the same flag variables, so the plan
// the policy checks, the --confirm gate and the MCP class are the same by
// construction; it is hidden from --help, the generated command index and the
// suggestions, and every run that uses it says so once on stderr.
//
// Not cobra's Deprecated field or pflag's MarkDeprecated: both print through
// the command's output stream, which hactl captures as the answer's stdout,
// so their notice would land inside a --json document.
// ---------------------------------------------------------------------------

const (
	// deprecatedAnnotation marks a deprecated command; the value is the
	// spelling that replaces it, e.g. "hactl auto rollback".
	deprecatedAnnotation = "hactl/deprecated"
	// deprecatedFlagAnnotation marks a deprecated flag; the value is the
	// spelling that replaces it, e.g. "--long-term", and, for a replacement
	// that is not the same variable, how it differs.
	deprecatedFlagAnnotation = "hactl/deprecated-flag"
)

// deprecatedCommand marks cmd as the deprecated spelling of replacement (a
// whole command line, "hactl config flow-start --options").
func deprecatedCommand(cmd *cobra.Command, replacement string) *cobra.Command {
	annotate(cmd, deprecatedAnnotation, replacement)
	cmd.Hidden = true
	cmd.Short = "Deprecated: use '" + replacement + "' instead"
	return cmd
}

// deprecateFlag marks cmd's local flag name as the deprecated spelling of
// replacement; the two together are refused (noteDeprecated). differs is ""
// when the old flag is bound to the replacement's variable — the same flag
// under two names — and otherwise says how the replacement answers
// differently, for the notice: "it also shows higher levels".
func deprecateFlag(cmd *cobra.Command, name, replacement, differs string) {
	f := cmd.Flags().Lookup(name)
	if f == nil {
		panic("deprecateFlag: --" + name + " is not a flag of " + cmd.CommandPath()) // a programming error
	}
	f.Hidden = true
	f.Usage = "deprecated: use " + replacement
	if err := cmd.Flags().SetAnnotation(name, deprecatedFlagAnnotation, []string{replacement, differs}); err != nil {
		panic("deprecateFlag: " + err.Error())
	}
}

// isDeprecatedCommand reports whether cmd is a deprecated spelling.
func isDeprecatedCommand(cmd *cobra.Command) bool {
	return cmd.Annotations[deprecatedAnnotation] != ""
}

// deprecatedFlagReplacement is the replacement of a deprecated flag, "" for
// any other.
func deprecatedFlagReplacement(f *pflag.Flag) string {
	if r := f.Annotations[deprecatedFlagAnnotation]; len(r) > 0 {
		return r[0]
	}
	return ""
}

// deprecatedFlagNote is how a deprecated flag's replacement answers
// differently, "" when it is the same flag under its new name.
func deprecatedFlagNote(f *pflag.Flag) string {
	if r := f.Annotations[deprecatedFlagAnnotation]; len(r) > 1 {
		return r[1]
	}
	return ""
}

// noteDeprecated writes one line per deprecated spelling this run used to
// errw, and refuses a deprecated flag given together with its replacement.
func noteDeprecated(cmd *cobra.Command, errw io.Writer) error {
	if isDeprecatedCommand(cmd) {
		writeDeprecationNotice(errw, "'"+cmd.CommandPath()+"'", "'"+cmd.Annotations[deprecatedAnnotation]+"'", "")
	}
	var used []*pflag.Flag
	// VisitAll and Changed, not Visit: Visit walks pflag's record of every
	// flag ever set on the set, which an in-process run (MCP) does not clear.
	cmd.Flags().VisitAll(func(f *pflag.Flag) {
		if f.Changed && deprecatedFlagReplacement(f) != "" {
			used = append(used, f)
		}
	})
	sort.Slice(used, func(i, j int) bool { return used[i].Name < used[j].Name })
	for _, f := range used {
		replacement := deprecatedFlagReplacement(f)
		if nf := cmd.Flags().Lookup(replacementFlagName(replacement)); nf != nil && nf.Changed {
			// The command line is wrong, as with any flag contract: usage.
			return &flagContractError{msg: fmt.Sprintf("--%s is the deprecated spelling of %s: pass --%s only",
				f.Name, replacement, nf.Name)}
		}
		writeDeprecationNotice(errw, "'--"+f.Name+"' on '"+cmd.CommandPath()+"'", "'"+replacement+"'", deprecatedFlagNote(f))
	}
	return nil
}

// writeDeprecationNotice says "use the replacement", never "the old spelling
// is now the replacement": where the two differ (`--errors` showed ERROR
// alone, `--level error` is a minimum) the note says how.
func writeDeprecationNotice(errw io.Writer, old, replacement, differs string) {
	if differs != "" {
		replacement += " instead (" + differs + ")"
	} else {
		replacement += " instead"
	}
	_, _ = fmt.Fprintf(errw, "deprecated: %s; use %s; the old spelling still works in this release and will be removed in the next\n",
		old, replacement)
}

// replacementFlagName is the flag a replacement spelling starts with:
// "long-term" for "--long-term", "level" for "--level error".
func replacementFlagName(replacement string) string {
	first, _, _ := strings.Cut(replacement, " ")
	return strings.TrimLeft(first, "-")
}
