package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/trim21/renovatebot-scheduler/internal/runner"
)

const (
	// claimHeartbeat is how often a running instance renews its claim.
	claimHeartbeat = 30 * time.Second
	// claimTTL is how long a claim survives without a heartbeat. A crashed
	// instance stops renewing it, and the run returns to the queue.
	claimTTL = 3 * time.Minute
	// reclaimInterval is how often expired claims are collected.
	reclaimInterval = time.Minute
	// scheduleScanInterval is how often repositories without a recent run are
	// looked for. The interval only needs to be precise for a 24h cadence.
	scheduleScanInterval = 10 * time.Minute
	// pruneInterval is how often runs past the retention window are removed.
	pruneInterval = time.Hour
)

// Scheduler runs the pending runs of the queue table.
//
// Pending work is written to the database before a run starts, so it survives a
// restart and is not lost when the process stops with runs still queued. Every
// row is claimed with an atomic update before it executes, which is what would
// let several scheduler instances share one queue: an instance keeps a claim
// alive with heartbeats, and a claim whose owner stopped heartbeating is
// returned to the queue.
type Scheduler struct {
	store    *Store
	executor Executor
	status   *commitStatusReporter
	instance string

	debounce         time.Duration
	scheduleInterval time.Duration
	retention        time.Duration
	retries          int
	backoff          time.Duration

	nudge chan struct{}
	sem   chan struct{}

	runCtx    context.Context
	runCancel context.CancelFunc
	stopCh    chan struct{}
	stopOnce  sync.Once
	wg        sync.WaitGroup
}

func NewScheduler(ctx context.Context, cfg *Config, store *Store, executor Executor, status *commitStatusReporter) *Scheduler {
	runCtx, runCancel := context.WithCancel(ctx)
	s := &Scheduler{
		store:            store,
		executor:         executor,
		status:           status,
		instance:         randomToken(8),
		debounce:         cfg.Debounce,
		scheduleInterval: cfg.ScheduleInterval,
		retention:        cfg.RunRetention,
		retries:          cfg.MaxRetries,
		backoff:          cfg.RetryBackoff,
		nudge:            make(chan struct{}, 1),
		sem:              make(chan struct{}, cfg.Concurrency),
		runCtx:           runCtx,
		runCancel:        runCancel,
		stopCh:           make(chan struct{}),
	}
	s.wg.Add(1)
	go s.loop()
	return s
}

// Enqueue records that repo needs a run. urgent skips the debounce window. A
// non-empty sha is the commit the run reports its status on; callers that have
// no commit (manual and scheduled runs) pass an empty one.
func (s *Scheduler) Enqueue(ctx context.Context, repo, trigger, sha string, urgent bool) error {
	select {
	case <-s.stopCh:
		return errors.New("scheduler is stopping")
	default:
	}

	dueAt := time.Now()
	if !urgent {
		dueAt = dueAt.Add(s.debounce)
	}
	if err := s.store.ScheduleRun(ctx, repo, trigger, sha, dueAt); err != nil {
		return err
	}
	s.wake()
	return nil
}

func (s *Scheduler) wake() {
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}

func (s *Scheduler) loop() {
	defer s.wg.Done()

	reclaim := time.NewTicker(reclaimInterval)
	defer reclaim.Stop()
	schedule := time.NewTicker(scheduleScanInterval)
	defer schedule.Stop()
	prune := time.NewTicker(pruneInterval)
	defer prune.Stop()

	if s.scheduleInterval > 0 {
		s.queueStaleRepos()
	}
	s.pruneRuns()

	for {
		s.dispatch()

		timer := time.NewTimer(s.nextWait())
		select {
		case <-s.stopCh:
			timer.Stop()
			return
		case <-s.nudge:
			timer.Stop()
		case <-timer.C:
		case <-reclaim.C:
			timer.Stop()
			s.reclaimClaims()
		case <-schedule.C:
			timer.Stop()
			if s.scheduleInterval > 0 {
				s.queueStaleRepos()
			}
		case <-prune.C:
			timer.Stop()
			s.pruneRuns()
		}
	}
}

// nextWait is how long the loop may sleep: until the earliest pending row is
// due, at most one scan interval.
func (s *Scheduler) nextWait() time.Duration {
	const minWait = 100 * time.Millisecond
	wait := reclaimInterval
	due, ok, err := s.store.NextDue(s.runCtx)
	if err != nil {
		logger.Error().Err(err).Msg("read next pending run")
		return wait
	}
	if !ok {
		return wait
	}
	if d := time.Until(due); d < wait {
		wait = d
	}
	if wait < minWait {
		return minWait
	}
	return wait
}

// dispatch starts as many due runs as the concurrency limit allows.
func (s *Scheduler) dispatch() {
	for {
		select {
		case s.sem <- struct{}{}:
		default:
			return
		}

		entries, err := s.store.ClaimDue(s.runCtx, s.instance, 1)
		if err != nil {
			logger.Error().Err(err).Msg("claim pending run")
			<-s.sem
			return
		}
		if len(entries) == 0 {
			<-s.sem
			return
		}

		entry := entries[0]
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() { <-s.sem }()
			s.execute(entry)
		}()
	}
}

func (s *Scheduler) execute(entry QueueEntry) {
	stopHeartbeat := s.heartbeat(entry.ID)
	defer stopHeartbeat()

	runID := newRunID()
	sha := ""
	if s.status != nil {
		sha = s.status.targetSHA(s.runCtx, entry.Repo, entry.DefaultBranch, entry.SHA)
		s.status.report(s.runCtx, entry.Repo, sha, "pending", "Renovate is running", runID)
	}

	var result runner.RunResult
	for attempt := 1; attempt <= s.retries+1; attempt++ {
		// Each attempt is its own run record, so a retry needs a new id. The
		// first one also backs the pending commit status.
		if attempt > 1 {
			runID = newRunID()
		}
		result = s.executor.Run(s.runCtx, runner.RunRequest{
			RunID:   runID,
			Repo:    entry.Repo,
			Trigger: entry.Trigger,
			Attempt: attempt,
		})
		if result.Err == nil && result.ExitCode == 0 {
			break
		}
		if attempt > s.retries {
			break
		}
		if !sleepContext(s.runCtx, time.Duration(attempt)*s.backoff) {
			break
		}
	}

	// The run context may be cancelled by a shutdown, but the outcome still has
	// to be recorded.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(s.runCtx), 30*time.Second)
	defer cancel()
	if s.runCtx.Err() != nil {
		// Shutting down: keep the row pending so it runs on the next start.
		if err := s.store.ReleaseQueue(finishCtx, entry.ID, s.instance); err != nil {
			logger.Error().Err(err).Str("repo", entry.Repo).Msg("release pending run")
		}
		return
	}
	if err := s.store.FinishQueue(finishCtx, entry.ID, s.instance); err != nil {
		logger.Error().Err(err).Str("repo", entry.Repo).Msg("finish pending run")
		return
	}
	if s.status != nil {
		state, description := statusState(result)
		s.status.report(finishCtx, entry.Repo, sha, state, description, runID)
	}
	s.wake()
}

// heartbeat renews the claim while the run executes, so a live instance keeps
// the row and a crashed one eventually loses it.
func (s *Scheduler) heartbeat(id int) func() {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(claimHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-s.runCtx.Done():
				return
			case <-ticker.C:
				if err := s.store.Heartbeat(s.runCtx, id, s.instance); err != nil {
					logger.Warn().Err(err).Msg("renew run claim")
				}
			}
		}
	}()
	return func() { close(done) }
}

// pruneRuns drops finished runs older than the retention window, together with
// the log stored on the same row.
func (s *Scheduler) pruneRuns() {
	if s.retention <= 0 {
		return
	}
	n, err := s.store.PruneRuns(s.runCtx, time.Now().Add(-s.retention))
	if err != nil {
		logger.Error().Err(err).Msg("prune old runs")
		return
	}
	if n > 0 {
		logger.Info().Int("runs", n).Dur("retention", s.retention).Msg("pruned old runs")
	}
}

func (s *Scheduler) reclaimClaims() {
	n, err := s.store.ReclaimStaleClaims(s.runCtx, time.Now().Add(-claimTTL))
	if err != nil {
		logger.Error().Err(err).Msg("reclaim stale claims")
		return
	}
	if n > 0 {
		logger.Warn().Int("runs", n).Msg("reclaimed runs of a stopped scheduler")
		s.wake()
	}
}

// Stop stops accepting events and waits for in-flight runs. Pending runs stay
// in the database and are picked up again on the next start.
func (s *Scheduler) Stop(timeout time.Duration) {
	s.stopOnce.Do(func() { close(s.stopCh) })

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(timeout):
		s.runCancel()
		<-done
	}
	s.runCancel()

	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(s.runCtx), 30*time.Second)
	defer cancel()
	n, err := s.store.ReleaseClaims(releaseCtx, s.instance)
	if err != nil {
		logger.Error().Err(err).Msg("release claims")
	} else if n > 0 {
		logger.Info().Int("runs", n).Msg("returned pending runs to the queue")
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
