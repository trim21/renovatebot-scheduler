package app

import (
	"time"
)

// queueStaleRepos queues a run for every enabled repository whose latest run
// started longer than the schedule interval ago and that has no pending run.
func (s *Scheduler) queueStaleRepos() {
	ctx := s.runCtx
	now := time.Now()

	recent, err := s.store.ReposRunSince(ctx, now.Add(-s.scheduleInterval))
	if err != nil {
		logger.Error().Err(err).Msg("check repositories due for a run")
		return
	}
	pending, err := s.store.QueueStates(ctx)
	if err != nil {
		logger.Error().Err(err).Msg("read pending runs")
		return
	}

	queued := 0
	for _, repo := range s.store.List(ctx) {
		if _, ok := recent[repo.FullName]; ok {
			continue
		}
		if _, ok := pending[repo.FullName]; ok {
			continue
		}
		if err := s.Enqueue(ctx, repo.FullName, "schedule", "", true); err != nil {
			logger.Error().Err(err).Str("repo", repo.FullName).Msg("queue scheduled run")
			continue
		}
		queued++
		logger.Info().Str("repo", repo.FullName).Msg("scheduled run due")
	}
	if queued > 0 {
		logger.Info().Int("repositories", queued).Msg("queued scheduled runs")
	}
}
