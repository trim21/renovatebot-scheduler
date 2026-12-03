package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func Main() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := Run(ctx); err != nil {
		logger.Error().Err(err).Msg("startup failed")
		return 1
	}
	return 0
}

func Run(ctx context.Context) error {
	logger = newLogger()

	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	store, err := OpenStore(ctx, cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error().Err(err).Msg("close store")
		}
	}()

	if n, err := store.FailStaleRuns(ctx); err != nil {
		logger.Warn().Err(err).Msg("mark interrupted runs as failed")
	} else if n > 0 {
		logger.Warn().Int("runs", n).Msg("marked interrupted runs as failed")
	}

	forgejo := NewForgejoClient(cfg.ForgejoURL)

	botUser := cfg.BotUser
	if botUser == "" {
		resolveCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		botUser, err = forgejo.CurrentUser(resolveCtx, cfg.RenovateToken)
		cancel()
		if err != nil {
			return fmt.Errorf("resolve BOT_USER with RENOVATE_TOKEN: %w", err)
		}
		logger.Info().Str("user", botUser).Msg("resolved renovate bot account")
	}
	if len(cfg.AllowedUsers) == 0 {
		logger.Warn().Str("user", botUser).Msg("ALLOWED_USERS is not set, only the bot account can sign in")
	}

	executor, err := NewRunner(cfg, store)
	if err != nil {
		return err
	}

	if preparer, ok := executor.(interface {
		Prepare(context.Context, io.Writer) error
	}); ok {
		prepareCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		if err := preparer.Prepare(prepareCtx, os.Stderr); err != nil {
			logger.Warn().Err(err).Msg("runner preparation failed, retrying on the first run")
		}
		cancel()
	}

	scheduler := NewScheduler(ctx, cfg, store, executor, newCommitStatusReporter(forgejo, cfg.RenovateToken, cfg.BaseURL))
	auth := NewAuth(ctx, cfg, forgejo, store)
	server := NewServer(cfg, store, forgejo, auth, scheduler, botUser)

	if cfg.ScheduleInterval > 0 {
		logger.Info().
			Dur("interval", cfg.ScheduleInterval).
			Msg("periodic runs enabled")
	}

	httpServer := &http.Server{
		Addr:              cfg.Addr,
		Handler:           server.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info().
			Str("addr", cfg.Addr).
			Str("base_url", cfg.BaseURL).
			Str("runner", string(cfg.Runner)).
			Msg("listening")
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		logger.Info().Msg("shutting down")
	}

	// Serving stops on request, so the shutdown budget starts from an
	// uncancelled context.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Warn().Err(err).Msg("http shutdown")
	}
	scheduler.Stop(cfg.ShutdownTimeout)
	return nil
}
