package app

import (
	"context"
	"fmt"
	"time"

	"github.com/trim21/renovatebot-scheduler/internal/runner"
)

const (
	// commitStatusContext groups the status Renovate runs set on a commit.
	commitStatusContext = "renovate"
	statusReportTimeout = 15 * time.Second
)

// commitStatusReporter reports the outcome of a run as a commit status, so the
// default branch shows whether Renovate has run for its head commit.
type commitStatusReporter struct {
	client  *ForgejoClient
	token   string
	baseURL string
}

func newCommitStatusReporter(client *ForgejoClient, token, baseURL string) *commitStatusReporter {
	return &commitStatusReporter{client: client, token: token, baseURL: baseURL}
}

// targetSHA is the commit the run reports on: the sha queued by a push event,
// or the current head of the default branch for every other trigger.
func (r *commitStatusReporter) targetSHA(ctx context.Context, fullName, branch, queued string) string {
	if queued != "" {
		return queued
	}
	if branch == "" {
		return ""
	}
	sha, err := r.client.BranchHead(ctx, r.token, fullName, branch)
	if err != nil {
		logger.Warn().Err(err).Str("repo", fullName).Msg("resolve default branch head for commit status")
		return ""
	}
	return sha
}

// report sets the status of sha. Reporting is best-effort: a Forgejo error must
// not change the outcome of the run. The context is detached from the caller so
// a status is still reported while the scheduler shuts down.
func (r *commitStatusReporter) report(ctx context.Context, fullName, sha, state, description, runID string) {
	if sha == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statusReportTimeout)
	defer cancel()

	err := r.client.CreateCommitStatus(ctx, r.token, fullName, sha, createCommitStatusOption{
		State:       state,
		Context:     commitStatusContext,
		Description: description,
		TargetURL:   r.baseURL + "/runs/" + runID,
	})
	if err != nil {
		logger.Warn().Err(err).Str("repo", fullName).Str("sha", sha).Msg("set commit status")
	}
}

// statusState maps a run result to the Forgejo commit status it represents.
func statusState(result runner.RunResult) (state, description string) {
	switch {
	case result.Err != nil:
		return "error", "Renovate could not run"
	case result.ExitCode != 0:
		return "failure", fmt.Sprintf("Renovate exited with code %d", result.ExitCode)
	default:
		return "success", "Renovate finished"
	}
}
