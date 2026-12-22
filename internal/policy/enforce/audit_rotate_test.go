package enforce

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Writers that meet a full log together rotate it once: the full generation is
// the one kept, and none of them is refused (an audit error refuses a write).
func TestConcurrentRotationKeepsTheFullGeneration(t *testing.T) {
	const writers = 8
	for range 50 {
		a := NewAudit(t.TempDir())
		if err := os.MkdirAll(filepath.Dir(a.Path()), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a.Path(), make([]byte, AuditRotateBytes), 0o600); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range writers {
			wg.Go(func() {
				if err := a.Append([]AuditLine{{Command: "x"}}); err != nil {
					t.Errorf("Append: %v", err)
				}
			})
		}
		wg.Wait()
		fi, err := os.Stat(a.Path() + ".1")
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() < AuditRotateBytes {
			t.Fatalf("policy-audit.log.1 holds %d bytes, want the full generation of %d", fi.Size(), AuditRotateBytes)
		}
	}
}
