package cmd

import (
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
)

// The one duration grammar (D-388).
//
// Duration flags used to answer to three grammars: `--since`, `--dead`,
// `--idle` and `--older` accepted `30d` through one parser, `--wait` and
// `--timeout` were pflag durations and `--resample` called time.ParseDuration,
// so `--since 30d` worked and `--wait 1d` was refused — while `--help` printed
// `--dead duration` and `--wait duration` alike and `--idle string` for a value
// of the first grammar. Every duration flag is now a durationFlag, and
// durationFlag parses with parseDuration and nothing else;
// TestEveryDurationFlagUsesTheOneParser holds the tree and the source to that.

// maxDurationDays is the most days a duration can hold without overflowing
// time.Duration (~292 years).
const maxDurationDays = 106751

// parseDuration reads Go's duration syntax (`90s`, `15m`, `1h30m`) with whole
// days in front of it (`7d`, `1d12h`), units in either case (`24H`: the
// companion's `since` always folded case, and `companion logs --since 24H`
// worked before the grammar was shared). A sign may lead the whole value; each
// flag's own range rule (a look-back is not negative, a bucket is positive)
// is its consumer's, with its own wording.
//
// Its refusals are the flag contract's (D-383): a value the command cannot
// read is the same mistake as one pflag cannot, so a --json caller reads
// `usage`.
func parseDuration(s string) (time.Duration, error) {
	invalid := &flagContractError{"invalid duration: " + s}
	rest := strings.ToLower(s)
	neg := false
	switch {
	case strings.HasPrefix(rest, "-"):
		neg, rest = true, rest[1:]
	case strings.HasPrefix(rest, "+"):
		rest = rest[1:]
	}
	if rest == "" || strings.HasPrefix(rest, "-") || strings.HasPrefix(rest, "+") {
		return 0, invalid
	}
	var d time.Duration
	if before, after, found := strings.Cut(rest, "d"); found {
		days, err := strconv.Atoi(before)
		if err != nil || days < 0 || days > maxDurationDays || strings.HasPrefix(before, "+") {
			return 0, invalid
		}
		d = time.Duration(days) * 24 * time.Hour
		rest = after
		if rest == "" {
			if neg {
				d = -d
			}
			return d, nil
		}
		if strings.HasPrefix(rest, "-") || strings.HasPrefix(rest, "+") {
			return 0, invalid
		}
	}
	tail, err := time.ParseDuration(rest)
	if err != nil {
		return 0, invalid
	}
	d += tail
	if d < 0 { // overflowed
		return 0, invalid
	}
	if neg {
		d = -d
	}
	return d, nil
}

// durationFlag is every duration flag's pflag.Value. It writes through to the
// variable the command already reads — a string for the flags whose consumer
// wants the value as typed (`--since` names the window it covers), a
// time.Duration for the rest — and checks the grammar when the flag is
// parsed, so a value no command could read is refused before anything is sent.
type durationFlag struct {
	str *string
	dur *time.Duration
}

func (f *durationFlag) String() string {
	switch {
	case f.str != nil:
		return *f.str
	case f.dur != nil:
		return f.dur.String()
	}
	return ""
}

// Set parses v. An empty value on a string-backed flag is "not given" — the
// default of a flag such as `--resample` — and its consumer decides whether
// that is allowed.
func (f *durationFlag) Set(v string) error {
	if f.str != nil {
		if v != "" {
			if _, err := parseDuration(strings.TrimSpace(v)); err != nil {
				return err
			}
		}
		*f.str = v
		return nil
	}
	d, err := parseDuration(strings.TrimSpace(v))
	if err != nil {
		return err
	}
	*f.dur = d
	return nil
}

func (f *durationFlag) Type() string { return "duration" }

// usesTheOneDurationGrammar marks a pflag.Value that parses with
// parseDuration; TestEveryDurationFlagUsesTheOneParser accepts nothing else
// under the type name "duration".
func (f *durationFlag) usesTheOneDurationGrammar() {}

// durationStringVar declares a duration flag whose consumer reads the value as
// typed.
func durationStringVar(fs *pflag.FlagSet, p *string, name, value, usage string) {
	*p = value
	fs.Var(&durationFlag{str: p}, name, usage)
}

// durationVar declares a duration flag whose consumer reads a time.Duration.
func durationVar(fs *pflag.FlagSet, p *time.Duration, name string, value time.Duration, usage string) {
	*p = value
	fs.Var(&durationFlag{dur: p}, name, usage)
}
