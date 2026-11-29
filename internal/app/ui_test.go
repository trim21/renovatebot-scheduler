package app

import (
	"bytes"
	"testing"
	"time"
)

// TestTemplatesRender catches a template that names a missing define or field,
// which only fails at render time, not when the templates are parsed.
func TestTemplatesRender(t *testing.T) {
	tmpl := newTemplates()

	repo := &TrackedRepo{
		FullName:      "owner/repo",
		DefaultBranch: "main",
		Enabled:       true,
		EnabledBy:     "alice",
		EnabledAt:     time.Now(),
	}
	disabled := *repo
	disabled.Enabled = false

	finished := RunRecord{
		ID:         "20260101T000000-abcdef",
		Repo:       repo.FullName,
		Trigger:    "push",
		Attempt:    1,
		StartedAt:  time.Now().Add(-time.Minute),
		FinishedAt: time.Now(),
	}
	running := finished
	running.Attempt = 2
	running.Running = true
	runs := []RunRecord{finished, running}

	cases := []struct {
		name string
		data any
	}{
		{"login", pageData{}},
		{
			"index",
			pageData{
				Login: "alice",
				CSRF:  "csrf",
				Enabled: []repoRow{{
					FullName:      repo.FullName,
					DefaultBranch: repo.DefaultBranch,
					Status:        RepoStatus{Repo: repo.FullName, State: WorkerStateRunning, Queued: 1, Trigger: "push"},
					LastRun:       time.Now(),
				}, {
					FullName: "owner/never-ran",
					Status:   RepoStatus{Repo: "owner/never-ran", State: WorkerStateIdle},
				}},
			},
		},
		{
			"repos",
			pageData{
				Login: "alice",
				CSRF:  "csrf",
				Other: []repoRow{
					{FullName: "owner/available", DefaultBranch: "main"},
					{FullName: repo.FullName, DefaultBranch: "main", Tracked: true},
				},
			},
		},
		{"runs", pageData{Login: "alice", CSRF: "csrf", Runs: runs}},
		{"runs", pageData{Login: "alice", CSRF: "csrf", RepoFilter: repo.FullName, Runs: runs}},
		{"runs", pageData{Login: "alice", CSRF: "csrf"}},
		{"run", pageData{Login: "alice", CSRF: "csrf", Run: &running, Log: "log output"}},
		{"run", pageData{Login: "alice", CSRF: "csrf", Run: &finished, Log: "log output"}},
		{
			"repo",
			repoPage{
				Login:  "alice",
				CSRF:   "csrf",
				Repo:   repo,
				Status: RepoStatus{Repo: repo.FullName, State: WorkerStateQueued},
				Runs:   runs,
			},
		},
		{
			"repo",
			repoPage{
				Login:  "alice",
				CSRF:   "csrf",
				Repo:   &disabled,
				Status: RepoStatus{Repo: repo.FullName, State: WorkerStateIdle},
			},
		},
	}

	for _, tc := range cases {
		var buf bytes.Buffer
		if err := tmpl.ExecuteTemplate(&buf, tc.name, tc.data); err != nil {
			t.Errorf("render %q: %v", tc.name, err)
		}
		if buf.Len() == 0 {
			t.Errorf("render %q produced no output", tc.name)
		}
	}
}
