package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/trim21/renovatebot-scheduler/internal/runner"
	"github.com/trim21/renovatebot-scheduler/internal/runner/docker"
	"github.com/trim21/renovatebot-scheduler/internal/runner/system"
)

// maxLogBytes caps the captured log kept in memory and written to SQLite. The
// tail is kept because the useful part of a failed run is usually at the end.
const maxLogBytes = 16 << 20

// tailWriter keeps at most max bytes, dropping the oldest data once the limit
// is reached.
type tailWriter struct {
	mu        sync.Mutex
	max       int
	buf       []byte
	truncated bool
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.buf = append(w.buf, p...)
	if over := len(w.buf) - w.max; over > 0 {
		w.buf = append(w.buf[:0], w.buf[over:]...)
		w.truncated = true
	}
	return len(p), nil
}

func (w *tailWriter) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.truncated {
		return bytes.Clone(w.buf)
	}
	marker := []byte("# log truncated, showing the last bytes only\n")
	return append(marker, w.buf...)
}

// flushLogInterval is how often the log of an in-progress run is written to the
// database, so the detail page shows output before the run finishes.
const flushLogInterval = 2 * time.Second

// flushLogs periodically stores the log captured so far. The returned function
// stops the flusher and waits for it to exit.
func flushLogs(ctx context.Context, store *Store, runID string, writer *tailWriter, interval time.Duration) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := store.UpdateRunLog(ctx, runID, writer.Bytes()); err != nil {
					logger.Warn().Err(err).Str("run", runID).Msg("flush run log")
				}
			case <-stop:
				return
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// Executor runs Renovate and records the run in the store. The scheduler
// depends only on this interface, so the execution backend stays replaceable.
//
// A returned RunResult.Err means the run could not be executed at all (image
// pull failure, Docker socket unreachable, timeout). A non-zero ExitCode with a
// nil Err means Renovate ran and failed on its own.
type Executor interface {
	Run(ctx context.Context, req runner.RunRequest) runner.RunResult
}

type executor struct {
	backend runner.Runner
	store   *Store
	timeout time.Duration
}

func newExecutor(backend runner.Runner, store *Store, timeout time.Duration) *executor {
	return &executor{
		backend: backend,
		store:   store,
		timeout: timeout,
	}
}

// Prepare gives the backend a chance to do one-time setup. Runners without a
// preparation step are simply skipped.
func (e *executor) Prepare(ctx context.Context, log io.Writer) error {
	preparer, ok := e.backend.(runner.Preparer)
	if !ok {
		return nil
	}
	return preparer.Prepare(ctx, log)
}

func (e *executor) Run(ctx context.Context, req runner.RunRequest) runner.RunResult {
	runID := req.RunID
	if runID == "" {
		runID = newRunID()
		req.RunID = runID
	}

	started := time.Now()
	logWriter := &tailWriter{max: maxLogBytes}
	_, _ = fmt.Fprintf(logWriter, "# repo: %s\n# trigger: %s\n# attempt: %d\n# started: %s\n\n",
		req.Repo, req.Trigger, req.Attempt, started.UTC().Format(time.RFC3339))

	record := RunRecord{
		ID:        runID,
		Repo:      req.Repo,
		Trigger:   req.Trigger,
		Attempt:   req.Attempt,
		StartedAt: started,
	}
	var stopFlush func()
	if err := e.store.StartRun(ctx, record); err != nil {
		logger.Error().Err(err).Str("repo", req.Repo).Str("run", runID).Msg("record run start")
	} else {
		stopFlush = flushLogs(ctx, e.store, runID, logWriter, flushLogInterval)
	}

	runCtx, cancel := context.WithTimeout(ctx, e.timeout)
	result := e.backend.Run(runCtx, req, logWriter)
	cancel()

	if stopFlush != nil {
		stopFlush()
	}

	finished := time.Now()
	record.FinishedAt = finished
	record.ExitCode = result.ExitCode
	record.Error = errorString(result.Err)
	record.Log = logWriter.Bytes()
	if err := e.store.FinishRun(ctx, record); err != nil {
		logger.Error().Err(err).Str("repo", req.Repo).Str("run", runID).Msg("record run")
	}

	if result.Err != nil {
		logger.Warn().Err(result.Err).
			Str("repo", req.Repo).
			Str("run", runID).
			Int("exit_code", result.ExitCode).
			Dur("duration", finished.Sub(started)).
			Msg("renovate run failed")
	} else {
		logger.Info().
			Str("repo", req.Repo).
			Str("run", runID).
			Int("exit_code", result.ExitCode).
			Dur("duration", finished.Sub(started)).
			Msg("renovate run finished")
	}

	return result
}

// NewRunner builds the execution backend selected by RUNNER.
func NewRunner(cfg *Config, store *Store) (Executor, error) {
	extraConfig, err := runner.LoadExtraConfig()
	if err != nil {
		return nil, err
	}

	switch cfg.Runner {
	case runner.KindDocker:
		dockerCfg, err := docker.FromEnv()
		if err != nil {
			return nil, err
		}
		dockerCfg.Endpoint = cfg.ForgejoURL
		dockerCfg.Token = cfg.RenovateToken
		dockerCfg.ExtraConfig = extraConfig

		backend, err := docker.New(dockerCfg)
		if err != nil {
			return nil, err
		}
		return newExecutor(backend, store, cfg.RunTimeout), nil
	case runner.KindSystem:
		systemCfg := system.FromEnv()
		systemCfg.Endpoint = cfg.ForgejoURL
		systemCfg.Token = cfg.RenovateToken
		systemCfg.ExtraConfig = extraConfig
		return newExecutor(system.New(systemCfg), store, cfg.RunTimeout), nil
	default:
		return nil, fmt.Errorf("unsupported RUNNER %q, supported values: %q, %q",
			cfg.Runner, runner.KindDocker, runner.KindSystem)
	}
}
