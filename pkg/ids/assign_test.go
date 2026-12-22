package ids

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// Every hactl process of an instance shares ids.json (H-26). Each registry
// below opens the file itself, as a process does — flock is per open file — and
// every ID handed out must resolve to its own key afterwards. 16×20 keys on
// two hex digits also make the writers collide on short IDs.
func TestAssignConcurrentlyLosesNoID(t *testing.T) {
	const writers, each = 16, 20
	path := filepath.Join(t.TempDir(), "cache", "ids.json")
	printed := make([]map[string]string, writers)
	var wg sync.WaitGroup
	for w := range writers {
		printed[w] = map[string]string{}
		wg.Go(func() {
			for i := range each {
				key := fmt.Sprintf("automation.a%d/run%d", w, i)
				got, err := NewRegistry(path).Assign("trc", []string{key})
				if err != nil {
					t.Errorf("Assign(%s): %v", key, err)
					return
				}
				printed[w][got[0]] = key
			}
		})
	}
	wg.Wait()

	reg := NewRegistry(path)
	if err := reg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, m := range printed {
		if len(m) != each {
			t.Errorf("a writer was handed %d distinct IDs, want %d", len(m), each)
		}
		for id, key := range m {
			if got, ok := reg.Resolve(id); !ok || got != key {
				t.Errorf("%s was printed for %s but resolves to %q (found %v)", id, key, got, ok)
			}
		}
	}
}
