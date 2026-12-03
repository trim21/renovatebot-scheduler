package app

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/trim21/renovatebot-scheduler/internal/runner"
)

type fakeRunner struct {
	mu       sync.Mutex
	runs     []runner.RunRequest
	gate     chan struct{}
	failures int
}

func (f *fakeRunner) Run(ctx context.Context, req runner.RunRequest, _ io.Writer) runner.RunResult {
	f.mu.Lock()
	f.runs = append(f.runs, req)
	attempt := len(f.runs)
	failures := f.failures
	gate := f.gate
	f.mu.Unlock()

	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return runner.RunResult{ExitCode: -1, Err: ctx.Err()}
		}
	}
	if attempt <= failures {
		return runner.RunResult{ExitCode: 1}
	}
	return runner.RunResult{ExitCode: 0}
}

func (f *fakeRunner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runs)
}

func (f *fakeRunner) repos() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.runs))
	for _, run := range f.runs {
		out = append(out, run.Repo)
	}
	return out
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// startTestScheduler starts a scheduler on store. Tests that seed repositories
// have to do it before this call: the scheduler scans for due repositories as
// soon as it starts.
func startTestScheduler(t *testing.T, store *Store, backend runner.Runner, cfg Config) *Scheduler {
	t.Helper()
	scheduler := NewScheduler(context.Background(), &cfg, store, newExecutor(backend, store, time.Minute), nil)
	t.Cleanup(func() { scheduler.Stop(2 * time.Second) })
	return scheduler
}

// newTestScheduler starts a scheduler on a fresh, empty store.
func newTestScheduler(t *testing.T, backend runner.Runner, cfg Config) (*Scheduler, *Store) {
	t.Helper()
	store := newTestStore(t)
	return startTestScheduler(t, store, backend, cfg), store
}

func TestSchedulerCoalescesBurst(t *testing.T) {
	runner := &fakeRunner{}
	scheduler, store := newTestScheduler(t, runner, Config{Debounce: 40 * time.Millisecond, Concurrency: 1, RetryBackoff: time.Millisecond})
	putRepo(t, store, "owner/repo")

	for i := 0; i < 10; i++ {
		if err := scheduler.Enqueue(context.Background(), "owner/repo", "push", "", false); err != nil {
			t.Fatal(err)
		}
	}

	if !waitFor(t, 2*time.Second, func() bool { return runner.count() == 1 }) {
		t.Fatalf("got %d runs, want 1", runner.count())
	}
	// Nothing else may start: the whole burst was coalesced into one run.
	time.Sleep(150 * time.Millisecond)
	if got := runner.count(); got != 1 {
		t.Fatalf("got %d runs after settling, want 1", got)
	}
}

func TestSchedulerRunsAgainForEventDuringRun(t *testing.T) {
	gate := make(chan struct{})
	runner := &fakeRunner{gate: gate}
	scheduler, store := newTestScheduler(t, runner, Config{Debounce: 20 * time.Millisecond, Concurrency: 1, RetryBackoff: time.Millisecond})
	putRepo(t, store, "owner/repo")

	if err := scheduler.Enqueue(context.Background(), "owner/repo", "push", "", true); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 2*time.Second, func() bool { return runner.count() == 1 }) {
		t.Fatalf("first run did not start, got %d", runner.count())
	}

	// This event arrives while the first run is still in progress.
	if err := scheduler.Enqueue(context.Background(), "owner/repo", "push", "", false); err != nil {
		t.Fatal(err)
	}
	close(gate)

	if !waitFor(t, 3*time.Second, func() bool { return runner.count() == 2 }) {
		t.Fatalf("event during run was lost, got %d runs", runner.count())
	}
}

func TestSchedulerRetriesFailedRun(t *testing.T) {
	runner := &fakeRunner{failures: 1}
	scheduler, store := newTestScheduler(t, runner, Config{Debounce: 10 * time.Millisecond, Concurrency: 1, MaxRetries: 1, RetryBackoff: 10 * time.Millisecond})
	putRepo(t, store, "owner/repo")

	if err := scheduler.Enqueue(context.Background(), "owner/repo", "push", "", true); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 3*time.Second, func() bool { return runner.count() == 2 }) {
		t.Fatalf("got %d runs, want 2", runner.count())
	}
	if !waitFor(t, time.Second, func() bool {
		states, err := store.QueueStates(context.Background())
		return err == nil && len(states) == 0
	}) {
		t.Fatal("the finished run was not removed from the queue")
	}
}

func TestSchedulerStopRejectsNewWork(t *testing.T) {
	scheduler, store := newTestScheduler(t, &fakeRunner{}, Config{Debounce: 10 * time.Millisecond, Concurrency: 1, RetryBackoff: time.Millisecond})
	putRepo(t, store, "owner/repo")

	scheduler.Stop(time.Second)
	if err := scheduler.Enqueue(context.Background(), "owner/repo", "push", "", true); err == nil {
		t.Fatal("enqueue must fail after Stop")
	}
}

func TestSchedulerKeepsPendingRuns(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	putRepo(t, store, "owner/repo")

	// The debounce window outlives the scheduler, so the run is still pending
	// when it stops; a restart must find it in the queue.
	scheduler := NewScheduler(context.Background(), &Config{Debounce: time.Hour, Concurrency: 1, RetryBackoff: time.Millisecond}, store, newExecutor(&fakeRunner{}, store, time.Minute), nil)
	if err := scheduler.Enqueue(context.Background(), "owner/repo", "push", "", false); err != nil {
		t.Fatal(err)
	}
	scheduler.Stop(time.Second)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	states, err := reopened.QueueStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("pending run did not survive the restart: %+v", states)
	}
	if state := states["owner/repo"]; state.Trigger != "push" || state.Running {
		t.Fatalf("unexpected pending state: %+v", state)
	}
}

func TestSchedulerIndependentRepositories(t *testing.T) {
	runner := &fakeRunner{}
	scheduler, store := newTestScheduler(t, runner, Config{Debounce: 20 * time.Millisecond, Concurrency: 2, RetryBackoff: time.Millisecond})
	putRepo(t, store, "owner/a")
	putRepo(t, store, "owner/b")

	if err := scheduler.Enqueue(context.Background(), "owner/a", "push", "", false); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.Enqueue(context.Background(), "owner/b", "push", "", false); err != nil {
		t.Fatal(err)
	}

	if !waitFor(t, 2*time.Second, func() bool { return runner.count() == 2 }) {
		t.Fatalf("got %d runs, want 2", runner.count())
	}
}

// trackingRunner records how many runs overlap.
type trackingRunner struct {
	mu        sync.Mutex
	active    int
	maxActive int
	runs      int
	delay     time.Duration
}

func (r *trackingRunner) Run(ctx context.Context, req runner.RunRequest, _ io.Writer) runner.RunResult {
	r.mu.Lock()
	r.active++
	r.runs++
	if r.active > r.maxActive {
		r.maxActive = r.active
	}
	r.mu.Unlock()

	select {
	case <-time.After(r.delay):
	case <-ctx.Done():
	}

	r.mu.Lock()
	r.active--
	r.mu.Unlock()

	return runner.RunResult{}
}

func (r *trackingRunner) stats() (runs, maxActive int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs, r.maxActive
}

func TestSchedulerNeverOverlapsRunsForSameRepo(t *testing.T) {
	backend := &trackingRunner{delay: 60 * time.Millisecond}
	// Global concurrency is deliberately above 1: the per-repository guarantee
	// must not depend on it.
	scheduler, store := newTestScheduler(t, backend, Config{Debounce: 10 * time.Millisecond, Concurrency: 4, RetryBackoff: time.Millisecond})
	putRepo(t, store, "owner/repo")

	if err := scheduler.Enqueue(context.Background(), "owner/repo", "push", "", true); err != nil {
		t.Fatal(err)
	}
	if !waitFor(t, 2*time.Second, func() bool { runs, _ := backend.stats(); return runs == 1 }) {
		t.Fatal("first run did not start")
	}

	for i := 0; i < 5; i++ {
		if err := scheduler.Enqueue(context.Background(), "owner/repo", "push", "", false); err != nil {
			t.Fatal(err)
		}
	}

	if !waitFor(t, 3*time.Second, func() bool {
		runs, _ := backend.stats()
		states, err := store.QueueStates(context.Background())
		return err == nil && runs >= 2 && len(states) == 0
	}) {
		runs, maxActive := backend.stats()
		t.Fatalf("scheduler did not settle: %d runs, max %d", runs, maxActive)
	}

	runs, maxActive := backend.stats()
	if maxActive > 1 {
		t.Fatalf("%d Renovate processes overlapped for one repository (%d runs)", maxActive, runs)
	}
}

func TestSchedulerRunsDifferentReposConcurrently(t *testing.T) {
	backend := &trackingRunner{delay: 200 * time.Millisecond}
	scheduler, store := newTestScheduler(t, backend, Config{Debounce: 10 * time.Millisecond, Concurrency: 2, RetryBackoff: time.Millisecond})
	putRepo(t, store, "owner/a")
	putRepo(t, store, "owner/b")

	if err := scheduler.Enqueue(context.Background(), "owner/a", "push", "", true); err != nil {
		t.Fatal(err)
	}
	if err := scheduler.Enqueue(context.Background(), "owner/b", "push", "", true); err != nil {
		t.Fatal(err)
	}

	if !waitFor(t, 2*time.Second, func() bool { _, maxActive := backend.stats(); return maxActive >= 2 }) {
		runs, maxActive := backend.stats()
		t.Fatalf("different repositories did not run concurrently: %d runs, max %d", runs, maxActive)
	}
}

func TestSchedulerPrunesOldRuns(t *testing.T) {
	store := newTestStore(t)
	putRepo(t, store, "owner/repo")

	ctx := context.Background()
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := recordRun(store, RunRecord{
		ID:         "old",
		Repo:       "owner/repo",
		Trigger:    "push",
		StartedAt:  old,
		FinishedAt: old,
	}); err != nil {
		t.Fatal(err)
	}

	startTestScheduler(t, store, &fakeRunner{}, Config{
		Debounce:     time.Millisecond,
		Concurrency:  1,
		RetryBackoff: time.Millisecond,
		RunRetention: 7 * 24 * time.Hour,
	})

	if !waitFor(t, 2*time.Second, func() bool {
		_, found := store.FindRun(ctx, "old")
		return !found
	}) {
		t.Fatal("the run outside the retention window was not pruned on startup")
	}
}
