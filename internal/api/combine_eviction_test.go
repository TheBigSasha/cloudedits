package api

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestCombineManagerEvictionRemovesDirsOutsideLock(t *testing.T) {
	m := newCombineManager()
	baseDir := t.TempDir()

	var removeCalls atomic.Int64
	var lockHeldDuringRemove atomic.Bool
	m.removeDir = func(dir string) error {
		removeCalls.Add(1)
		// If m.mu were still held by addJob, TryLock would return false.
		if !m.mu.TryLock() {
			lockHeldDuringRemove.Store(true)
		} else {
			m.mu.Unlock()
		}
		return os.RemoveAll(dir)
	}

	makeJob := func(id, status string, subscribed bool) (*combineJob, string) {
		dir := filepath.Join(baseDir, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "out.exr"), exrMagicBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		subs := map[chan combineEvent]struct{}{}
		if subscribed {
			subs[make(chan combineEvent, 1)] = struct{}{}
		}
		return &combineJob{
			status: combineJobStatus{JobID: id, Status: status},
			jobDir: dir,
			subs:   subs,
		}, dir
	}

	// Seed 2 protected jobs (1 running, 1 terminal-with-subscriber) ahead of
	// terminal jobs to ensure eviction skips protected entries and only cleans
	// up eligible terminal jobs once maxCombineJobsKept is exceeded.
	runningJob, runningDir := makeJob("cmb_running", combineStatusRunning, false)
	subJob, subDir := makeJob("cmb_subscribed", combineStatusCompleted, true)
	m.addJob(runningJob)
	m.addJob(subJob)

	evictableDirs := make([]string, 0, maxCombineJobsKept)
	for i := 0; i < maxCombineJobsKept; i++ {
		j, dir := makeJob(fmt.Sprintf("cmb_term_%02d", i), combineStatusCompleted, false)
		evictableDirs = append(evictableDirs, dir)
		m.addJob(j)
	}

	// At this point we added 2 protected + 50 terminal = 52 jobs, so the oldest
	// 2 eligible terminal jobs must have been evicted and deleted outside m.mu.
	if lockHeldDuringRemove.Load() {
		t.Fatal("combineManager.addJob held m.mu while removing evicted job directory")
	}
	if got := removeCalls.Load(); got != 2 {
		t.Fatalf("expected 2 evicted dir removals, got %d", got)
	}
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("cmb_term_%02d", i)
		if m.getJob(id) != nil {
			t.Fatalf("expected %s to be evicted from map", id)
		}
		if _, err := os.Stat(evictableDirs[i]); !os.IsNotExist(err) {
			t.Fatalf("expected evicted dir %s to be deleted, stat err=%v", evictableDirs[i], err)
		}
	}
	// Protected jobs and remaining terminal jobs must still be present on disk.
	if m.getJob("cmb_running") == nil || m.getJob("cmb_subscribed") == nil {
		t.Fatal("protected running or subscribed job was unexpectedly evicted")
	}
	if _, err := os.Stat(runningDir); err != nil {
		t.Fatalf("running job dir missing: %v", err)
	}
	if _, err := os.Stat(subDir); err != nil {
		t.Fatalf("subscribed job dir missing: %v", err)
	}
	if _, err := os.Stat(evictableDirs[2]); err != nil {
		t.Fatalf("retained terminal job dir missing: %v", err)
	}

	// Concurrent addJob + getJob stress under -race (another goroutine may
	// legitimately hold m.mu while this one runs os.RemoveAll, so restore
	// standard os.RemoveAll here).
	m.mu.Lock()
	m.removeDir = os.RemoveAll
	m.mu.Unlock()

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				id := fmt.Sprintf("cmb_race_%d_%02d", worker, i)
				j, _ := makeJob(id, combineStatusCompleted, false)
				m.addJob(j)
				_ = m.getJob(id)
			}
		}(g)
	}
	wg.Wait()

	m.mu.Lock()
	kept := len(m.jobs)
	m.mu.Unlock()
	if kept > maxCombineJobsKept {
		t.Fatalf("expected <= %d jobs kept after concurrent eviction, got %d", maxCombineJobsKept, kept)
	}
}
