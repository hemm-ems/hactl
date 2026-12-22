package ids

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/hemm-ems/hactl/internal/instancelock"
)

// Registry maps full keys to stable short IDs (e.g. "trc:a7").
// Persists to a JSON file between runs.
type Registry struct {
	entries map[string]string
	reverse map[string]string
	path    string
	mu      sync.RWMutex
}

// NewRegistry creates a Registry backed by the given file path.
func NewRegistry(path string) *Registry {
	return &Registry{
		entries: make(map[string]string),
		reverse: make(map[string]string),
		path:    path,
	}
}

// Load reads persisted IDs from disk. No-op if the file doesn't exist.
func (r *Registry) Load() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	data, err := os.ReadFile(filepath.Clean(r.path))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("reading ids file: %w", err)
	}

	var stored map[string]string
	if err := json.Unmarshal(data, &stored); err != nil {
		return fmt.Errorf("parsing ids file: %w", err)
	}

	r.entries = stored
	r.reverse = make(map[string]string, len(stored))
	for k, v := range stored {
		r.reverse[v] = k
	}
	return nil
}

// Save writes the registry to disk, creating directories as needed.
func (r *Registry) Save() error {
	r.mu.RLock()
	defer r.mu.RUnlock()

	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(filepath.Clean(dir), 0o750); err != nil {
		return fmt.Errorf("creating ids directory: %w", err)
	}

	data, err := json.MarshalIndent(r.entries, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding ids: %w", err)
	}
	return writeFileAtomic(filepath.Clean(r.path), data)
}

// writeFileAtomic replaces path with data through a temporary file in the same
// directory and a rename: every hactl process of an instance shares ids.json
// (H-26), and a rewrite in place let a concurrent reader parse half of it
// (D-366b). The temporary file is created 0600, the mode ids.json always had.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return fmt.Errorf("writing ids: %w", err)
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("writing ids: %w", werr)
	}
	return nil
}

// Assign returns the stable short ID of each key, in order, and persists the
// new ones. It holds the file's lock from reading it to replacing it: two
// hactl processes minting at once (H-26) otherwise overwrote each other's
// entries, and an ID one of them had printed resolved to nothing — or, where
// both had minted the same one, to the other's key.
//
// The IDs are valid for display even when err is not nil; they may then not
// resolve later. A lock that cannot be taken is such an error, and the file is
// written without it: a filesystem that has no locks still keeps IDs.
func (r *Registry) Assign(prefix string, keys []string) ([]string, error) {
	lock, lockErr := instancelock.AcquireFile(filepath.Clean(r.path))
	defer lock.Release()
	loadErr := r.Load()

	known := len(r.entries)
	out := make([]string, len(keys))
	for i, key := range keys {
		out[i] = r.GetOrCreate(prefix, key)
	}
	var saveErr error
	if len(r.entries) != known {
		saveErr = r.Save()
	}
	return out, errors.Join(lockErr, loadErr, saveErr)
}

// GetOrCreate returns the stable short ID for the given prefix+key.
func (r *Registry) GetOrCreate(prefix, key string) string {
	r.mu.Lock()
	defer r.mu.Unlock()

	fullKey := prefix + ":" + key
	if id, ok := r.entries[fullKey]; ok {
		return id
	}

	id := r.generate(prefix, key)
	r.entries[fullKey] = id
	r.reverse[id] = fullKey
	return id
}

// Resolve returns the original key for a short ID (without prefix).
func (r *Registry) Resolve(shortID string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	fullKey, ok := r.reverse[shortID]
	if !ok {
		return "", false
	}
	_, after, found := strings.Cut(fullKey, ":")
	if !found {
		return fullKey, true
	}
	return after, true
}

func (r *Registry) generate(prefix, key string) string {
	h := sha256.Sum256([]byte(key))
	hexStr := hex.EncodeToString(h[:])

	for length := 2; length <= len(hexStr); length++ {
		candidate := prefix + ":" + hexStr[:length]
		if _, collision := r.reverse[candidate]; !collision {
			return candidate
		}
	}
	return prefix + ":" + hexStr
}
