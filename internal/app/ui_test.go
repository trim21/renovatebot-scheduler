package app

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
		if tc.name == "run" && !strings.Contains(buf.String(), "/log.txt") {
			t.Error("the run page does not link to the log download")
		}
	}
}

func TestRunLogDownload(t *testing.T) {
	store := newTestStore(t)
	putRepo(t, store, "owner/repo")

	const runID = "20260101T000000-abcdef"
	logText := "line one\r\nline two  \nno trailing newline"
	now := time.Now()
	if err := recordRun(store, RunRecord{
		ID:         runID,
		Repo:       "owner/repo",
		Trigger:    "push",
		StartedAt:  now.Add(-time.Minute),
		FinishedAt: now,
		Log:        []byte(logText),
	}); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{BaseURL: "http://example.test"}
	auth := NewAuth(context.Background(), cfg, nil, store)
	sess, err := auth.sessions.Create(context.Background(), "alice", &oauthToken{
		AccessToken:  "token",
		RefreshToken: "refresh",
		expiry:       time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(cfg, store, nil, auth, nil, "bot")

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/runs/"+runID+"/log.txt", nil)
	req.AddCookie(&http.Cookie{Name: "sid", Value: sess.ID})
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	wantHeaders := map[string]string{
		"Content-Type":            "text/plain; charset=utf-8",
		"Content-Disposition":     `attachment; filename="` + runID + `.log"`,
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "default-src 'none'",
		"Cache-Control":           "no-store",
	}
	for name, want := range wantHeaders {
		if got := rec.Header().Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := rec.Body.String(); got != logText {
		t.Errorf("body was modified:\nwant %q\ngot  %q", logText, got)
	}

	// A run that does not exist is a 404, not an empty download.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/runs/does-not-exist/log.txt", nil)
	req.AddCookie(&http.Cookie{Name: "sid", Value: sess.ID})
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing run: status %d, want 404", rec.Code)
	}
}
