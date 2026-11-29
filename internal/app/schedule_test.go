package app

import (
	"context"
	"sort"
	"testing"
	"time"
)

func TestQueueStaleRepos(t *testing.T) {
	runner := &fakeRunner{}
	// Seed before the scheduler starts: it scans for due repositories as soon
	// as its loop runs, which would otherwise race with the fixtures below.
	store := newTestStore(t)

	for _, name := range []string{"owner/never", "owner/fresh", "owner/stale"} {
		putRepo(t, store, name)
	}

	now := time.Now().UTC().Truncate(time.Second)
	record := func(repo string, started time.Time) {
		t.Helper()
		if err := recordRun(store, RunRecord{
			ID:         "run-" + repo,
			Repo:       repo,
			Trigger:    "push",
			StartedAt:  started,
			FinishedAt: started.Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	record("owner/fresh", now.Add(-time.Hour))
	record("owner/stale", now.Add(-25*time.Hour))

	scheduler := startTestScheduler(t, store, runner, Config{
		Debounce:         time.Millisecond,
		Concurrency:      1,
		RetryBackoff:     time.Millisecond,
		ScheduleInterval: 24 * time.Hour,
	})

	scheduler.queueStaleRepos()

	if !waitFor(t, 3*time.Second, func() bool { return runner.count() == 2 }) {
		t.Fatalf("got %d runs, want 2", runner.count())
	}
	got := runner.repos()
	sort.Strings(got)
	if want := []string{"owner/never", "owner/stale"}; got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("unexpected repositories queued: %v", got)
	}

	// Every repository now has a recent run, so a second scan queues nothing.
	scheduler.queueStaleRepos()
	time.Sleep(200 * time.Millisecond)
	if got := runner.count(); got != 2 {
		t.Fatalf("second scan queued more runs: %d", got)
	}
}

func TestQueueStaleReposSkipsPending(t *testing.T) {
	runner := &fakeRunner{gate: make(chan struct{})}
	store := newTestStore(t)
	putRepo(t, store, "owner/repo")

	scheduler := startTestScheduler(t, store, runner, Config{
		Debounce:         time.Millisecond,
		Concurrency:      1,
		RetryBackoff:     time.Millisecond,
		ScheduleInterval: time.Hour,
	})

	scheduler.queueStaleRepos()
	if !waitFor(t, 2*time.Second, func() bool { return runner.count() == 1 }) {
		t.Fatal("the repository was not queued")
	}

	// The run is blocked, so the repository must not be queued again.
	scheduler.queueStaleRepos()
	states, err := store.QueueStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	state, ok := states["owner/repo"]
	if !ok || !state.Running || state.Rerun {
		t.Fatalf("a pending run was queued again while one is running: %+v", state)
	}
}
