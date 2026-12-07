// Command checkmarkers fails while an oracle marker is unresolved.
//
// A marker records an assumption about Home Assistant that nobody has checked
// against a live instance (workspace AGENTS.md, "Spec before code"). Markers
// may exist on a branch; they may not merge. `make check-markers` runs this
// over every file git tracks or would track in the repository; `make
// lint-workspace` runs it over the workspace's `SPEC-*.md` mini-specs beside
// the checkout, where the markers of a feature that has not opened its branch
// yet live (D-375).
//
// The lint used to be `git grep "NEEDS ORACLE"`: exact and case-sensitive, so
// `[needs oracle: …]`, `[NEEDS-ORACLE: …]` and a marker wrapped across two
// comment lines all merged (review 2026-12-06, lane D, M21b–d). A marker is now
// any spelling of the two words — any case, joined by spaces, hyphens,
// underscores or nothing, and across a line break with the next line's comment
// leader (`//`, `#`, `*`, `>`) between them — in the marker's shape: opened by
// `[`, or followed by the `:` that introduces its question or the `]` that
// closes it. The two words in running prose ("the two … markers in this file")
// are a reference to the convention, not an assumption. Two marker-shaped
// spellings are not markers either:
//
//   - a mention of the syntax, whose question is only an ellipsis
//     (`[NEEDS ORACLE: …]`, `[NEEDS ORACLE: ...]`), as prose describing the
//     convention writes it;
//   - a struck-through marker (`~~[NEEDS ORACLE: …]~~`), the convention the
//     workspace mini-specs use to keep a resolved question beside its answer.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// marker matches the two words in any spelling a person might type. The
// separator class is whitespace (a line break included), hyphen and
// underscore, plus the comment leaders a wrapped marker picks up on its second
// line.
var marker = regexp.MustCompile(`(?i)\bneeds[\s\-_/#*>]*oracle\b`)

// exempt are the files that state the convention itself.
var exempt = map[string]bool{"Makefile": true, "AGENTS.md": true}

// hit is one unresolved marker.
type hit struct {
	file string
	line int
	text string
}

// find returns the unresolved markers in one file's content.
func find(name string, data []byte) []hit {
	if bytes.IndexByte(data, 0) >= 0 {
		return nil // binary
	}
	var out []hit
	for _, loc := range marker.FindAllIndex(data, -1) {
		if !shaped(data, loc) || mention(data[loc[1]:]) || struck(data, loc[0]) {
			continue
		}
		line := 1 + bytes.Count(data[:loc[0]], []byte("\n"))
		start := bytes.LastIndexByte(data[:loc[0]], '\n') + 1
		end := bytes.IndexByte(data[loc[0]:], '\n')
		if end < 0 {
			end = len(data) - loc[0]
		}
		out = append(out, hit{file: name, line: line, text: strings.TrimSpace(string(data[start : loc[0]+end]))})
	}
	return out
}

// shaped reports whether the two words at loc are in the marker's shape:
// opened by `[`, or followed by `:` or `]`.
func shaped(data []byte, loc []int) bool {
	before := bytes.TrimRight(data[:loc[0]], " \t")
	if len(before) > 0 && before[len(before)-1] == '[' {
		return true
	}
	after := bytes.TrimLeft(data[loc[1]:], " \t")
	return len(after) > 0 && (after[0] == ':' || after[0] == ']')
}

// mention reports whether the text after the two words is a question that is
// only an ellipsis: the syntax being described, not a question being asked.
func mention(rest []byte) bool {
	r := bytes.TrimLeft(rest, " \t")
	if len(r) == 0 || r[0] != ':' {
		return false
	}
	q, _, ok := bytes.Cut(r[1:], []byte("]"))
	if !ok {
		return false
	}
	switch strings.TrimSpace(string(q)) {
	case "…", "...":
		return true
	}
	return false
}

// struck reports whether the match at pos sits inside a `~~…~~` span on its
// own line.
func struck(data []byte, pos int) bool {
	start := bytes.LastIndexByte(data[:pos], '\n') + 1
	return bytes.Count(data[start:pos], []byte("~~"))%2 == 1
}

// repoFiles lists what `git grep --untracked` searched: every tracked file and
// every untracked one .gitignore does not exclude.
func repoFiles() ([]string, error) {
	out, err := exec.CommandContext(context.Background(), "git", "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err != nil {
		return nil, fmt.Errorf("listing the repository's files: %w", err)
	}
	var files []string
	for f := range strings.SplitSeq(strings.TrimRight(string(out), "\x00"), "\x00") {
		if f != "" && !exempt[f] {
			files = append(files, f)
		}
	}
	return files, nil
}

// workspaceSpecs lists the mini-specs at the workspace root, or none when the
// checkout has no workspace beside it (CI, a clone on its own).
func workspaceSpecs(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "SPEC-*.md"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("checkmarkers", flag.ContinueOnError)
	fs.SetOutput(stdout)
	specs := fs.String("specs", "", "check the SPEC-*.md files in this workspace directory instead of the repository")
	if err := fs.Parse(args); err != nil {
		return err
	}

	var files []string
	var err error
	if *specs != "" {
		files, err = workspaceSpecs(*specs)
		if err != nil {
			return err
		}
		if len(files) == 0 {
			_, _ = fmt.Fprintf(stdout, "no SPEC-*.md in %s — no workspace beside this checkout, nothing to check\n", *specs)
			return nil
		}
	} else if files, err = repoFiles(); err != nil {
		return err
	}

	var hits []hit
	for _, f := range files {
		data, readErr := os.ReadFile(f) //nolint:gosec // paths come from git or from the workspace glob the caller named
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				continue // deleted in the working tree, still in the index
			}
			return readErr
		}
		hits = append(hits, find(f, data)...)
	}
	if len(hits) == 0 {
		if *specs != "" {
			_, _ = fmt.Fprintf(stdout, "%d workspace spec(s), no unresolved oracle marker\n", len(files))
		}
		return nil
	}
	for _, h := range hits {
		_, _ = fmt.Fprintf(stdout, "%s:%d: %s\n", h.file, h.line, h.text)
	}
	return fmt.Errorf("%d unresolved oracle marker(s) — probe a live Home Assistant, then remove them (or strike a workspace spec's resolved marker through)", len(hits))
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(1)
	}
}
