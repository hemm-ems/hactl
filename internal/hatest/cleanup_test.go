//go:build integration

package hatest

import (
	"os"
	"path/filepath"
	"testing"
)

// rigTemp points the rigs' temp directories at a directory of this test's own.
// t.TempDir would fail the test over files it cannot delete, which is the same
// question these tests ask, but with a worse message.
func rigTemp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return dir
}

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(dir, "hatest-*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

// #258: every rig left its instance dir and its config dir behind, 19 GB in
// under a week. It takes a real HA, because what makes removal hard is what HA
// wrote: on Linux, root-owned directories.
func TestAStoppedRigLeavesNoDirectories(t *testing.T) {
	tmp := rigTemp(t)
	var inst *Instance
	t.Run("rig", func(t *testing.T) {
		inst = Start(t, WithFixture("basic"))
		if _, err := os.Stat(filepath.Join(inst.configDir, ".storage")); err != nil {
			t.Errorf("HA wrote no .storage, so this rig doesn't test removing one: %v", err)
		}
		if got := leftovers(t, tmp); len(got) != 2 {
			t.Errorf("a running rig should have an instance dir and a config dir under %s, got %v", tmp, got)
		}
	})
	if got := leftovers(t, tmp); len(got) != 0 {
		t.Errorf("stopped rig left %v", got)
	}
	inst.Stop() // a second stop, as StopAll after a Start would be, is harmless
}

func TestARigThatNeverStartedLeavesNoDirectories(t *testing.T) {
	tmp := rigTemp(t)
	if _, err := start(WithFixture("basic"), WithImage("localhost:1/hactl/no-such-image:none")); err == nil {
		t.Fatal("started a rig from an image that doesn't exist")
	}
	if got := leftovers(t, tmp); len(got) != 0 {
		t.Errorf("failed start left %v", got)
	}
}

func TestStopAllKeepsTheDirectoriesOfAFailedRun(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed bool
		env    string
		want   int
	}{
		{"passed", false, "", 0},
		{"failed", true, "", 2},
		{"passed, kept on request", false, "1", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := rigTemp(t)
			t.Setenv(keepRigEnv, tc.env)
			dir, err := createInstanceDir("http://localhost:1", "token")
			if err != nil {
				t.Fatal(err)
			}
			configDir := filepath.Join(tmp, "hatest-config-1")
			if err := os.Mkdir(configDir, 0o750); err != nil {
				t.Fatal(err)
			}
			register(&Instance{dir: dir, configDir: configDir})
			StopAll(tc.failed)
			if got := leftovers(t, tmp); len(got) != tc.want {
				t.Errorf("want %d directories left, got %v", tc.want, got)
			}
		})
	}
}
