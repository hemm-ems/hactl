package cmd

import (
	"slices"
	"sync"

	"github.com/spf13/cobra"

	"github.com/hemm-ems/hactl/internal/mcpserver"
)

// ---------------------------------------------------------------------------
// The command vocabulary (D-361).
//
// One leaf name, one meaning. verbVocabulary is the closed set of leaf names
// the tree may use: what each is (its MCP class, D-364), whether it takes
// --confirm, the policy verbs it may charge, the decision that owns it, and
// the words a caller guesses for it. TestCommandVocabulary holds every leaf of
// the live tree to it; a new verb is a new row here, decided first.
//
// Synonyms are hints, never aliases: installVerbSynonyms puts them on the
// leaf as cobra SuggestFor, in every family that has no leaf of that name, and
// unknownSubcommand answers a synonym with those leaves alone.
// ---------------------------------------------------------------------------

// verbSpec is one verb of the dictionary.
type verbSpec struct {
	class    mcpserver.Class
	confirm  bool
	policy   []string // the policy verbs the command may charge; none for a read
	decision int      // the docs/decisions.md row (D-nnn) that decides this verb
	synonyms []string // words a caller guesses for it: hints, never leaf names
	// except lists the commands spelled with this verb whose class differs,
	// each with its own row: path → the class, confirm and decision it has.
	except map[string]verbSpec
	// aliasOnly: only deprecated spellings are named with this verb; the row
	// goes with the last of them (D-379).
	aliasOnly bool
}

var (
	readVerb  = verbSpec{class: mcpserver.ClassRead, decision: 361}
	writeVerb = func(policy ...string) verbSpec {
		return verbSpec{class: mcpserver.ClassWrite, confirm: true, policy: policy, decision: 361}
	}
)

// with returns s with the given decision and synonyms.
func (s verbSpec) with(decision int, synonyms ...string) verbSpec {
	s.decision = decision
	s.synonyms = synonyms
	return s
}

// aliasOnlyRow marks s as a verb only deprecated spellings are named with.
func (s verbSpec) aliasOnlyRow() verbSpec {
	s.aliasOnly = true
	return s
}

var verbVocabulary = map[string]verbSpec{
	// Reads.
	"ls":        readVerb.with(361, "list", "all", "index", "enumerate"),
	"show":      readVerb.with(361, "get", "info", "describe", "view", "inspect", "details"),
	"cat":       readVerb.with(361, "dump", "export", "print", "yaml"),
	"diff":      readVerb.with(361, "compare", "delta"),
	"hist":      readVerb.with(361, "history", "timeline", "graph"),
	"who":       readVerb.with(361, "blame", "changed-by", "author"),
	"related":   readVerb.with(361, "refs", "references", "deps", "uses"),
	"anomalies": readVerb.with(361, "anomaly", "outliers"),
	"eval":      readVerb.with(361, "render", "evaluate", "test"),
	"grep":      readVerb.with(48, "search", "find"),
	"scan":      readVerb.with(10, "find", "search", "usages", "grep", "refs"),
	"validate":  readVerb.with(361, "check", "verify", "dangling"),
	"check":     readVerb.with(361, "allowed", "can", "may"),
	"lint":      readVerb.with(361, "validate", "verify"),
	"review":    readVerb.with(361, "summary", "audit"),
	"status":    readVerb.with(361, "state", "health", "ping"),
	"logs":      readVerb.with(361, "log"),
	"entries":   readVerb.with(361, "ls", "list", "integrations"),
	"files":     readVerb.with(361, "tree"),
	"file":      readVerb.with(361, "cat", "read"),
	"block":     readVerb.with(361, "snippet"),
	"resources": readVerb.with(361, "resource", "js"),
	"refresh":   readVerb.with(360, "update", "reload", "sync", "rebuild"),
	"log":       readVerb.with(361, "logs", "errors", "warnings"),
	"changes":   readVerb.with(361, "changelog", "recent", "events", "logbook"),
	"health":    readVerb.with(361, "status", "check", "doctor"),
	"issues":    readVerb.with(361, "repairs", "problems"),
	"rtfm":      readVerb.with(363, "manual", "docs", "man"),
	"version":   readVerb.with(361, "ver"),
	"clear":     writeVerb("delete").with(361, "purge", "wipe", "flush", "reset", "delete", "remove"),
	"flow-inspect": {class: mcpserver.ClassWrite, policy: []string{"create", "edit"}, decision: 365,
		synonyms: []string{"flow-show", "flow-status", "inspect-flow"}},

	// Writes: each previews by default and applies with --confirm.
	"create":     writeVerb("create").with(361, "new", "make", "add"),
	"delete":     writeVerb("delete").with(361, "remove", "rm", "del", "destroy", "erase", "purge", "drop"),
	"apply":      writeVerb("edit").with(361, "update", "edit", "put", "write", "push", "set", "upload", "deploy"),
	"rollback":   writeVerb("edit").with(361, "undo", "revert", "restore"),
	"restore":    writeVerb("create").with(282, "undo", "undelete", "untrash", "recover"),
	"write":      writeVerb("edit", "create", "delete").with(407, "put", "upload", "save", "edit", "apply", "push"),
	"split":      writeVerb("edit", "create").with(407, "extract", "move-block", "decompose", "cleanup"),
	"rm":         writeVerb("delete").with(267, "remove", "del", "unlink"),
	"block-rm":   writeVerb("edit").with(321, "remove-block", "block-delete", "rm-block", "block-remove"),
	"empty":      writeVerb("delete").with(361, "clear", "purge", "flush"),
	"replace":    writeVerb("edit").with(361, "substitute", "sub", "swap", "rewrite", "rename"),
	"save":       writeVerb("edit").with(361, "put", "write", "upload", "apply", "update", "push"),
	"rename":     writeVerb("edit", "create").with(361, "mv", "move"),
	"set-area":   writeVerb("edit").with(382, "area", "assign-area", "move", "place", "room"),
	"set-label":  writeVerb("edit").with(382, "label", "labels", "tag", "add-label", "remove-label", "unlabel"),
	"run":        writeVerb("control").with(361, "execute", "exec", "start", "trigger", "fire"),
	"call":       writeVerb("control").with(361, "invoke", "run", "execute", "exec"),
	"merge":      writeVerb("edit").with(361, "combine", "join", "migrate", "continue"),
	"flow-start": writeVerb("create", "edit").with(380, "start", "begin", "add-integration", "options-flow"),
	"flow-step":  writeVerb("create", "edit").with(361, "step", "submit", "next"),
	"fix":        writeVerb("edit").with(406, "repair", "resolve", "confirm", "solve"),
	"ignore":     writeVerb("edit").with(406, "dismiss", "hide", "mute", "snooze"),
	"options":    writeVerb("edit").with(380).aliasOnlyRow(), // `config options`, deprecated (D-379)
	"config":     writeVerb("edit").with(361, "conf", "set", "push", "upload"),
	"up":         writeVerb("control").with(361, "start", "connect", "enable"),
	"down":       writeVerb("control").with(361, "stop", "disconnect", "disable"),

	// The owner's commands, refused over MCP with the owner hint (D-149).
	"add":      {class: mcpserver.ClassOwner, decision: 163, synonyms: []string{"create", "new"}},
	"activate": {class: mcpserver.ClassOwner, decision: 163, synonyms: []string{"enable", "use", "load", "apply"}},

	// Never over MCP: the server itself, and interactive setup.
	"mcp":   {class: mcpserver.ClassNever, decision: 361, synonyms: []string{"server", "serve"}},
	"setup": {class: mcpserver.ClassNever, decision: 361, synonyms: []string{"init", "configure", "login"}},
}

func init() {
	// `cache clear` empties the local cache, which destroys no truth: a read
	// everywhere, without --confirm (D-360).
	spec := verbVocabulary["clear"]
	spec.except = map[string]verbSpec{"hactl cache clear": readVerb.with(360)}
	verbVocabulary["clear"] = spec
	// `config restore` writes a backup back over its file (D-407).
	spec = verbVocabulary["restore"]
	spec.except = map[string]verbSpec{"hactl config restore": writeVerb("edit", "create", "delete").with(407)}
	verbVocabulary["restore"] = spec
	cobra.OnInitialize(installVerbSynonyms)
}

var installVerbSynonymsOnce sync.Once

// installVerbSynonyms puts each verb's synonyms on the leaves spelled with it
// as cobra SuggestFor — in a family, only the words no sibling is named. It
// runs once, from cobra's initializers (after every init() has built the
// tree, before an unknown subcommand is answered), and from the tests.
func installVerbSynonyms() {
	installVerbSynonymsOnce.Do(func() { installSynonymsUnder(rootCmd) })
}

func installSynonymsUnder(group *cobra.Command) {
	for _, c := range group.Commands() {
		installSynonymsUnder(c)
		spec, ok := verbVocabulary[c.Name()]
		if !ok || isFamilyGroup(c) {
			continue // a family's SuggestFor names its noun, by hand
		}
		for _, word := range spec.synonyms {
			if childNamedExactly(group, word) == nil && !slices.Contains(c.SuggestFor, word) {
				c.SuggestFor = append(c.SuggestFor, word)
			}
		}
	}
}

func childNamedExactly(group *cobra.Command, name string) *cobra.Command {
	for _, c := range group.Commands() {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

// synonymLeaves returns the children of group that name holds as a synonym:
// the verbs the caller meant when they typed it.
func synonymLeaves(group *cobra.Command, name string) []string {
	var out []string
	for _, c := range group.Commands() {
		if c.IsAvailableCommand() && slices.Contains(c.SuggestFor, name) {
			out = append(out, c.Name())
		}
	}
	return out
}

// flagSynonyms maps a command's canonical flag to the names callers guess for
// it (D-361). No command declares a guess beside its canonical (a deprecated,
// hidden spelling aside), and the hint is only reached for a flag the command
// does not have, so it never contradicts one; TestFlagSynonymsAreNeverDeclared.
var flagSynonyms = map[string][]string{
	"pattern":     {"filter", "match", "search", "grep", "query", "glob"},
	"domain":      {"type", "kind", "entity-domain"},
	"integration": {"platform", "integration-domain"},
	"top":         {"limit", "head", "first", "count"},
	"since":       {"hours", "days", "window", "last", "age", "from"},
	"confirm":     {"yes", "apply", "execute", "commit"},
	"json":        {"format", "output", "machine"},
	"level":       {"severity", "errors", "warnings", "min-level"},
	"long-term":   {"statistics", "lts", "long-term-statistics"},
	"data":        {"payload", "body", "args", "json-data"},
}

// flagSynonymHint answers an unknown flag that is a known guess for a flag
// this command has: "" for any other.
func flagSynonymHint(cmd *cobra.Command, name string) string {
	if cmd == nil || name == "" {
		return ""
	}
	for canonical, guesses := range flagSynonyms {
		if !slices.Contains(guesses, name) {
			continue
		}
		f := cmd.Flags().Lookup(canonical)
		// `floor create --level` is Home Assistant's storey number, not a
		// log level: a level guess is only answered by a level that is one.
		if f == nil || f.Hidden || (canonical == "level" && f.Value.Type() != "string") {
			continue
		}
		return "this command spells it --" + canonical + ": " + f.Usage
	}
	return ""
}
