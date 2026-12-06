package mcpserver

import (
	"strings"
	"testing"
)

// TestGate is the gate's answer per class. Which class a command has is
// derived from the command tree in internal/cmd (D-364) and held to the
// policy's write census there (TestMCPClassIsThePolicyCommandCensus).
func TestGate(t *testing.T) {
	read := Command{Path: "hactl ent ls", Class: ClassRead}
	write := Command{Path: "hactl svc call", Class: ClassWrite}
	flagged := Command{Path: "hactl config show", Class: ClassWrite, WriteFlag: "--probe-options-flow"}
	never := Command{Path: "hactl setup", Class: ClassNever}
	owner := Command{Path: "hactl policy activate", Class: ClassOwner}
	group := Command{Path: "hactl stats", Class: ClassGroup}
	unknown := Command{Path: "hactl frobnicate"}
	tests := []struct {
		name        string
		cmd         Command
		allowWrites bool
		want        Decision
	}{
		{"read allowed read-only", read, false, Allowed},
		{"read allowed with writes", read, true, Allowed},
		{"write blocked read-only", write, false, BlockedReadOnly},
		{"write allowed with flag", write, true, Allowed},
		{"flag-dependent write blocked read-only", flagged, false, BlockedReadOnly},
		{"flag-dependent write allowed with writes", flagged, true, Allowed},
		{"never blocked", never, false, BlockedAlways},
		{"never blocked despite writes", never, true, BlockedAlways},
		{"owner blocked despite writes", owner, true, BlockedAlways},
		{"group allowed", group, false, Allowed},
		{"unclassified blocked", unknown, true, BlockedUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := Gate(tt.cmd, tt.allowWrites)
			if got != tt.want {
				t.Errorf("Gate(%+v, %v) = %v, want %v", tt.cmd, tt.allowWrites, got, tt.want)
			}
			if got != Allowed && reason == "" {
				t.Errorf("Gate(%+v, %v) blocked without a reason", tt.cmd, tt.allowWrites)
			}
		})
	}
}

func TestGateReadOnlyReasonNamesFlag(t *testing.T) {
	_, reason := Gate(Command{Path: "hactl svc call", Class: ClassWrite}, false)
	if !strings.Contains(reason, "--allow-writes") {
		t.Errorf("read-only block reason should mention --allow-writes, got %q", reason)
	}
}

// A line that is a write only because of a flag says which flag, so the caller
// can drop it and run the read (D-364, D-365).
func TestGateReadOnlyReasonNamesTheWriteFlag(t *testing.T) {
	_, reason := Gate(Command{Path: "hactl config show", Class: ClassWrite, WriteFlag: "--probe-options-flow"}, false)
	if !strings.Contains(reason, "--probe-options-flow") || !strings.Contains(reason, "--allow-writes") {
		t.Errorf("the refusal should name the write flag and --allow-writes, got %q", reason)
	}
}

func TestGateOwnerReasonEndsWithTheOwnerHint(t *testing.T) {
	_, reason := Gate(Command{Path: "hactl agent add", Class: ClassOwner}, true)
	if !strings.HasSuffix(reason, ownerHint) {
		t.Errorf("owner refusal should end with the owner hint, got %q", reason)
	}
}
