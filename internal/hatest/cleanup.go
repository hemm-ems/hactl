//go:build integration || livefire

package hatest

import (
	"context"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"time"
)

// keepRigEnv keeps every rig's directories, passed or failed, for a look at
// what HA wrote.
const keepRigEnv = "HACTL_KEEP_RIG"

// live holds every instance that was started and not yet stopped, so that
// StopAll needs no list of them. The integration tier's TestMain kept one by
// hand and it had drifted: two shared rigs were missing from it.
var live struct {
	sync.Mutex

	rigs []*Instance
}

func register(i *Instance) {
	live.Lock()
	defer live.Unlock()
	live.rigs = append(live.rigs, i)
}

// unregister reports whether i was still live, which makes stopping idempotent.
func unregister(i *Instance) bool {
	live.Lock()
	defer live.Unlock()
	for n, rig := range live.rigs {
		if rig == i {
			live.rigs = append(live.rigs[:n], live.rigs[n+1:]...)
			return true
		}
	}
	return false
}

// StopAll stops every instance that is still running. TestMain calls it after
// m.Run() with whether the run failed; a failed run keeps the directories.
func StopAll(failed bool) {
	live.Lock()
	rigs := append([]*Instance(nil), live.rigs...)
	live.Unlock()
	for _, i := range rigs {
		i.stop(failed)
	}
}

// Stop terminates the container and removes the instance's directories.
func (i *Instance) Stop() { i.stop(false) }

func (i *Instance) stop(failed bool) {
	if !unregister(i) {
		return
	}
	i.discard(failed || os.Getenv(keepRigEnv) != "")
}

// discard terminates the container and then removes or keeps the directories:
// while HA runs it writes into configDir, so the order matters.
func (i *Instance) discard(keep bool) {
	if i.container != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if !keep {
			i.openConfigDir(ctx)
		}
		_ = i.container.Terminate(ctx)
	}
	for _, dir := range []string{i.dir, i.configDir} {
		if dir == "" {
			continue
		}
		if keep {
			slog.Info("hatest: keeping rig directory", "dir", dir)
			continue
		}
		// Logged, not fatal: a leftover directory says nothing about hactl.
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("hatest: rig directory not removed", "dir", dir, "error", err)
		}
	}
}

// openConfigDir lets this process delete what HA wrote. On Linux a bind mount
// keeps the container's ownership, so the directories HA creates (.storage, for
// one) belong to root here, and deleting a file takes write permission on the
// directory holding it. Only root can grant that, and root is in the container.
// Docker Desktop maps the ownership to the host user and needs none of this.
func (i *Instance) openConfigDir(ctx context.Context) {
	if runtime.GOOS != "linux" || i.configDir == "" {
		return
	}
	code, out, err := i.Exec(ctx, "find", "/config", "-type", "d", "-exec", "chmod", "a+rwx", "{}", "+")
	if err != nil || code != 0 {
		slog.Warn("hatest: could not open the config dir for removal", "dir", i.configDir, "exit", code, "output", out, "error", err)
	}
}
