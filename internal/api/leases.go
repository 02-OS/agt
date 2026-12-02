package api

import (
	"path/filepath"
	"strings"
	"sync"
)

var (
	activeRunsMu sync.RWMutex
	activeRuns   = map[string]int{}
)

// acquireActiveRun records an in-memory lease for an ephemeral run ID
// (such as verify_* or codex_*) so cleanup, GC, and retention never destroy it
// while it is in flight. The returned release function is idempotent.
func acquireActiveRun(runID string) func() {
	if runID == "" {
		return func() {}
	}
	activeRunsMu.Lock()
	activeRuns[runID]++
	activeRunsMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			activeRunsMu.Lock()
			if n := activeRuns[runID]; n <= 1 {
				delete(activeRuns, runID)
			} else {
				activeRuns[runID] = n - 1
			}
			activeRunsMu.Unlock()
		})
	}
}

// IsRunActive reports whether runID currently holds an active in-memory lease
// or an active OS file lock at <dataDir>/runs/<runID>/.active.lock.
func IsRunActive(dataDir, runID string) bool {
	if runID == "" {
		return false
	}
	activeRunsMu.RLock()
	live := activeRuns[runID] > 0
	activeRunsMu.RUnlock()
	if live {
		return true
	}
	if strings.TrimSpace(dataDir) == "" || !safeRunDirName(runID) {
		return false
	}
	return isActiveLockHeld(filepath.Join(dataDir, "runs", runID, ".active.lock"))
}
