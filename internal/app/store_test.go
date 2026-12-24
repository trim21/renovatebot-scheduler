package app

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestForceSQLiteTimeParams(t *testing.T) {
	got, err := forceSQLiteTimeParams("file:/tmp/test.db?_timezone=Local&_time_format=datetime&_texttotime=0&_pragma=busy_timeout(5000)&mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("_timezone") != "UTC" || q.Get("_time_format") != "sqlite" || q.Get("_texttotime") != "1" {
		t.Fatalf("driver time params were not forced: %s", got)
	}
	if q.Get("_pragma") != "busy_timeout(5000)" || q.Get("mode") != "ro" {
		t.Fatalf("unrelated params were not preserved: %s", got)
	}
}

func TestOpenStoreMigratesLegacyUnixTimestamps(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open(dbDriver, "file:"+filepath.Join(dir, "scheduler.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}

	base := time.Now().UTC().Truncate(time.Second)
	enabledAt := base
	startedAt := base.Add(time.Minute)
	finishedAt := startedAt.Add(time.Minute)
	dueAt := startedAt.Add(1500 * time.Millisecond)
	expiresAt := base.Add(24 * time.Hour)

	statements := []struct {
		query string
		args  []any
	}{
		{
			`INSERT INTO repos (full_name, default_branch, hook_id, hook_token, enabled_by, enabled_at, enabled)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{"owner/repo", "main", int64(1), "token", "alice", enabledAt.Unix(), true},
		},
		{
			`INSERT INTO runs (id, trigger, attempt, started_at, finished_at, exit_code, error, repo_id)
			 VALUES (?, ?, ?, ?, NULL, -1, '', 1)`,
			[]any{"run-running", "push", 1, startedAt.Unix()},
		},
		{
			`INSERT INTO runs (id, trigger, attempt, started_at, finished_at, exit_code, error, repo_id)
			 VALUES (?, ?, ?, ?, ?, 0, '', 1)`,
			[]any{"run-finished", "push", 1, startedAt.Unix(), finishedAt.Unix()},
		},
		{
			`INSERT INTO sessions (id, login, csrf_token, expires_at, access_token, refresh_token, token_expiry)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			[]any{"sid-1", "alice", "csrf", expiresAt.Unix(), "access", "refresh", int64(0)},
		},
		{
			`INSERT INTO queues (repo_id, trigger, sha, due_at, claimed_by, claimed_at, rerun)
			 VALUES (1, 'push', '', ?, '', ?, 0)`,
			[]any{dueAt.UnixMilli(), int64(0)},
		},
	}
	for _, stmt := range statements {
		if _, err := db.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = OpenStore(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	repo, ok := store.Get(ctx, "owner/repo")
	if !ok || !repo.EnabledAt.Equal(enabledAt) {
		t.Fatalf("legacy enabled_at was not migrated: %+v (found %v)", repo, ok)
	}
	running, ok := store.FindRun(ctx, "run-running")
	if !ok || !running.StartedAt.Equal(startedAt) || !running.Running || !running.FinishedAt.IsZero() {
		t.Fatalf("legacy running run was not migrated: %+v (found %v)", running, ok)
	}
	finished, ok := store.FindRun(ctx, "run-finished")
	if !ok || !finished.FinishedAt.Equal(finishedAt) || finished.Running {
		t.Fatalf("legacy finished run was not migrated: %+v (found %v)", finished, ok)
	}
	sessions, err := store.LoadSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || !sessions[0].Expires.Equal(expiresAt) || !sessions[0].TokenExpiry.IsZero() {
		t.Fatalf("legacy session was not migrated: %+v", sessions)
	}
	due, ok, err := store.NextDue(ctx)
	if err != nil || !ok || !due.Equal(dueAt) {
		t.Fatalf("legacy due_at was not migrated: %v (found %v, err %v)", due, ok, err)
	}
	var claimedAt time.Time
	if err := store.db.GetContext(ctx, &claimedAt, `SELECT claimed_at FROM queues`); err != nil {
		t.Fatal(err)
	}
	if !claimedAt.IsZero() {
		t.Fatalf("legacy zero claimed_at was not migrated: %v", claimedAt)
	}
}

func putRepo(t *testing.T, store *Store, fullName string) {
	t.Helper()
	if err := store.Put(context.Background(), &TrackedRepo{
		FullName:      fullName,
		DefaultBranch: "main",
		HookID:        1,
		HookToken:     "token-" + fullName,
		EnabledAt:     time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoreRepositories(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}

	repo := &TrackedRepo{
		FullName:      "owner/repo",
		DefaultBranch: "main",
		HookID:        42,
		HookToken:     "token-1",
		EnabledBy:     "alice",
		EnabledAt:     time.Now(),
	}
	if err := store.Put(context.Background(), repo); err != nil {
		t.Fatal(err)
	}

	got, ok := store.Get(context.Background(), "owner/repo")
	if !ok || got.HookID != 42 || got.HookToken != "token-1" {
		t.Fatalf("unexpected repo: %+v (found %v)", got, ok)
	}
	if byToken, ok := store.GetByToken(context.Background(), "token-1"); !ok || byToken.FullName != "owner/repo" {
		t.Fatalf("unexpected lookup by token: %+v (found %v)", byToken, ok)
	}
	if _, ok := store.GetByToken(context.Background(), "missing"); ok {
		t.Fatal("unknown token found")
	}

	repo.HookID = 43
	repo.HookToken = "token-2"
	if err := store.Put(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	if updated, _ := store.Get(context.Background(), "owner/repo"); updated.HookID != 43 || updated.HookToken != "token-2" {
		t.Fatalf("update was not persisted: %+v", updated)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	list := reopened.List(context.Background())
	if len(list) != 1 || list[0].FullName != "owner/repo" {
		t.Fatalf("repos were not persisted: %+v", list)
	}
	if err := reopened.Delete(context.Background(), "owner/repo"); err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Get(context.Background(), "owner/repo"); ok {
		t.Fatal("repo still present after delete")
	}
	if err := reopened.Delete(context.Background(), "owner/repo"); err != nil {
		t.Fatal(err)
	}
}

func TestStoreRunsForRepo(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := time.Now().UTC().Truncate(time.Second)
	putRepo(t, store, "owner/a")
	putRepo(t, store, "owner/b")
	runs := []struct {
		id   string
		repo string
	}{
		{"run-1", "owner/a"},
		{"run-2", "owner/b"},
		{"run-3", "owner/a"},
	}
	for i, item := range runs {
		if err := recordRun(store, RunRecord{
			ID:         item.id,
			Repo:       item.repo,
			StartedAt:  base.Add(time.Duration(i) * time.Second),
			FinishedAt: base.Add(time.Duration(i)*time.Second + time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := store.RunsForRepo(context.Background(), "owner/a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "run-3" || got[1].ID != "run-1" {
		t.Fatalf("unexpected runs for owner/a: %+v", got)
	}

	none, err := store.RunsForRepo(context.Background(), "owner/unknown", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("expected no runs for an unknown repository, got %+v", none)
	}
}

func TestStoreRuns(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := time.Now().UTC().Truncate(time.Second)
	putRepo(t, store, "owner/repo")
	for i := 0; i < 5; i++ {
		if err := recordRun(store, RunRecord{
			ID:         fmt.Sprintf("run-%d", i),
			Repo:       "owner/repo",
			Trigger:    "push",
			Attempt:    i + 1,
			StartedAt:  base.Add(time.Duration(i) * time.Second),
			FinishedAt: base.Add(time.Duration(i)*time.Second + time.Minute),
			ExitCode:   i,
			Log:        []byte("line-1\nline-2\n"),
		}); err != nil {
			t.Fatal(err)
		}
	}

	recent, err := store.RecentRuns(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 2 || recent[0].ID != "run-4" || recent[1].ID != "run-3" {
		t.Fatalf("unexpected recent runs: %+v", recent)
	}
	if recent[0].Log != nil {
		t.Fatal("RecentRuns should not load log bodies")
	}

	found, ok := store.FindRun(context.Background(), "run-1")
	if !ok || found.ExitCode != 1 || len(found.Log) == 0 {
		t.Fatalf("unexpected run: %+v (found %v)", found, ok)
	}
	if _, ok := store.FindRun(context.Background(), "nope"); ok {
		t.Fatal("unknown run found")
	}

	text, err := store.ReadRunLog(context.Background(), "run-1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if text != "line-1\nline-2" {
		t.Fatalf("unexpected log tail: %q", text)
	}
	if _, err := store.ReadRunLog(context.Background(), "nope", 10); err == nil {
		t.Fatal("missing run log did not return an error")
	}
}

func TestStoreReposWithLastRun(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := time.Now().UTC().Truncate(time.Second)
	for _, name := range []string{"owner/a", "owner/b", "owner/c"} {
		putRepo(t, store, name)
	}
	for _, item := range []struct {
		id       string
		repo     string
		finished time.Time
	}{
		{"run-1", "owner/a", base.Add(time.Minute)},
		{"run-2", "owner/a", base.Add(time.Hour + time.Minute)},
		{"run-3", "owner/b", base.Add(2*time.Hour + time.Minute)},
	} {
		if err := recordRun(store, RunRecord{
			ID:         item.id,
			Repo:       item.repo,
			StartedAt:  item.finished.Add(-time.Minute),
			FinishedAt: item.finished,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// An unfinished run must not replace the last completed one.
	if err := store.StartRun(context.Background(), RunRecord{
		ID:        "run-live",
		Repo:      "owner/a",
		StartedAt: base.Add(3 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	got, err := store.ReposWithLastRun(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("expected three repositories, got %+v", got)
	}
	want := map[string]time.Time{
		"owner/a": base.Add(time.Hour + time.Minute),
		"owner/b": base.Add(2*time.Hour + time.Minute),
	}
	for i, name := range []string{"owner/a", "owner/b", "owner/c"} {
		if got[i].FullName != name || got[i].DefaultBranch != "main" {
			t.Fatalf("unexpected row %d: %+v", i, got[i])
		}
		if !got[i].LastRun.Time.Equal(want[name]) {
			t.Fatalf("unexpected last run for %s: %v", name, got[i].LastRun)
		}
	}
}

func TestStoreDisableKeepsRunsAndDeleteCascades(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	putRepo(t, store, "owner/repo")
	base := time.Now().UTC().Truncate(time.Second)
	if err := recordRun(store, RunRecord{
		ID:         "run-1",
		Repo:       "owner/repo",
		StartedAt:  base,
		FinishedAt: base.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.Disable(context.Background(), "owner/repo"); err != nil {
		t.Fatal(err)
	}
	if repos := store.List(context.Background()); len(repos) != 0 {
		t.Fatalf("disabled repository is still listed: %+v", repos)
	}
	if _, ok := store.Get(context.Background(), "owner/repo"); ok {
		t.Fatal("disabled repository is still returned by Get")
	}
	runs, err := store.RunsForRepo(context.Background(), "owner/repo", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("disabling dropped the run history: %+v", runs)
	}

	putRepo(t, store, "owner/repo")
	if repos := store.List(context.Background()); len(repos) != 1 {
		t.Fatalf("re-enabled repository is not listed: %+v", repos)
	}

	if err := store.Delete(context.Background(), "owner/repo"); err != nil {
		t.Fatal(err)
	}
	runs, err = store.RunsForRepo(context.Background(), "owner/repo", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 0 {
		t.Fatalf("deleting the repository kept its runs: %+v", runs)
	}
}

func recordRun(store *Store, record RunRecord) error {
	if err := store.StartRun(context.Background(), record); err != nil {
		return err
	}
	return store.FinishRun(context.Background(), record)
}

func TestStoreRunningRun(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	start := time.Now().UTC().Truncate(time.Second)
	putRepo(t, store, "owner/repo")
	if err := store.StartRun(context.Background(), RunRecord{
		ID:        "run-live",
		Repo:      "owner/repo",
		Trigger:   "push",
		Attempt:   1,
		StartedAt: start,
	}); err != nil {
		t.Fatal(err)
	}

	record, ok := store.FindRun(context.Background(), "run-live")
	if !ok || !record.Running {
		t.Fatalf("expected a running record, got %+v (found %v)", record, ok)
	}
	if !record.FinishedAt.IsZero() {
		t.Fatalf("running record has finished_at set: %v", record.FinishedAt)
	}

	runs, err := store.RecentRuns(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || !runs[0].Running {
		t.Fatalf("expected the running run in the list, got %+v", runs)
	}

	if err := store.UpdateRunLog(context.Background(), "run-live", []byte("partial output\n")); err != nil {
		t.Fatal(err)
	}
	text, err := store.ReadRunLog(context.Background(), "run-live", 10)
	if err != nil {
		t.Fatal(err)
	}
	if text != "partial output" {
		t.Fatalf("unexpected in-progress log: %q", text)
	}

	n, err := store.FailStaleRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected 1 stale run, got %d", n)
	}
	record, _ = store.FindRun(context.Background(), "run-live")
	if record.Running || !strings.Contains(record.Error, "interrupted") {
		t.Fatalf("stale run not marked interrupted: %+v", record)
	}

	if err := store.StartRun(context.Background(), RunRecord{ID: "run-done", Repo: "owner/repo", StartedAt: start}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(context.Background(), RunRecord{
		ID:         "run-done",
		FinishedAt: start.Add(time.Minute),
		ExitCode:   0,
		Log:        []byte("done\n"),
	}); err != nil {
		t.Fatal(err)
	}
	record, _ = store.FindRun(context.Background(), "run-done")
	if record.Running || record.ExitCode != 0 || record.Duration() != time.Minute {
		t.Fatalf("unexpected finished record: %+v", record)
	}
	if text, err := store.ReadRunLog(context.Background(), "run-done", 10); err != nil || text != "done" {
		t.Fatalf("unexpected finished log: %q (err %v)", text, err)
	}
}

// started_at is stored as text and ordered lexicographically, so timestamps
// written in different zones must still sort by instant.
func TestStoreRunOrderIgnoresTimeZone(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := time.Now().UTC().Truncate(time.Second)
	putRepo(t, store, "owner/repo")
	jst := time.FixedZone("JST", 9*3600)
	est := time.FixedZone("EST", -5*3600)
	runs := []struct {
		id     string
		start  time.Time
		expect int
	}{
		{"run-jst", base.Add(-2 * time.Hour).In(jst), 2},
		{"run-utc", base.Add(-time.Hour), 1},
		{"run-est", base.In(est), 0},
	}
	for _, item := range runs {
		if err := recordRun(store, RunRecord{
			ID:         item.id,
			Repo:       "owner/repo",
			StartedAt:  item.start,
			FinishedAt: item.start.Add(time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	records, err := store.RecentRuns(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != len(runs) {
		t.Fatalf("expected %d runs, got %+v", len(runs), records)
	}
	for _, item := range runs {
		if got := records[item.expect].ID; got != item.id {
			t.Fatalf("position %d: expected %s, got %s", item.expect, item.id, got)
		}
	}
}

func TestStoreSessionExpiryIgnoresTimeZone(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Now().In(time.FixedZone("JST", 9*3600))
	for _, record := range []SessionRecord{
		{ID: "expired", Login: "alice", CSRF: "a", Expires: now.Add(-time.Minute)},
		{ID: "live", Login: "bob", CSRF: "b", Expires: now.Add(time.Hour)},
	} {
		if err := store.PutSession(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}

	records, err := store.LoadSessions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].ID != "live" {
		t.Fatalf("expected only the live session, got %+v", records)
	}
}

func TestStorePruneRuns(t *testing.T) {
	store, err := OpenStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	putRepo(t, store, "owner/repo")
	ctx := context.Background()
	now := time.Now()

	record := func(id string, started time.Time, finished time.Time) {
		t.Helper()
		if err := recordRun(store, RunRecord{
			ID:         id,
			Repo:       "owner/repo",
			Trigger:    "push",
			StartedAt:  started,
			FinishedAt: finished,
			Log:        []byte("log of " + id),
		}); err != nil {
			t.Fatal(err)
		}
	}
	record("old", now.Add(-8*24*time.Hour), now.Add(-8*24*time.Hour))
	record("recent", now.Add(-time.Hour), now.Add(-time.Hour))
	// A run still in progress has no finish time and must survive.
	if err := store.StartRun(ctx, RunRecord{
		ID:        "running",
		Repo:      "owner/repo",
		Trigger:   "push",
		StartedAt: now.Add(-9 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	n, err := store.PruneRuns(ctx, now.Add(-7*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("pruned %d runs, want 1", n)
	}

	if _, found := store.FindRun(ctx, "old"); found {
		t.Fatal("the run outside the retention window was kept")
	}
	if record, found := store.FindRun(ctx, "recent"); !found || len(record.Log) == 0 {
		t.Fatal("the recent run was pruned")
	}
	if _, found := store.FindRun(ctx, "running"); !found {
		t.Fatal("an in-progress run was pruned")
	}
}

func TestStoreRunLogReturnsRawBytes(t *testing.T) {
	store, err := OpenStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	putRepo(t, store, "owner/repo")
	ctx := context.Background()
	// Trailing whitespace, CRLF and no final newline must survive untouched:
	// the download endpoint dumps the stored log.
	log := []byte("line one\r\n\nline two  \nlast line without newline")
	if err := recordRun(store, RunRecord{
		ID:         "20260101T000000-abcdef",
		Repo:       "owner/repo",
		Trigger:    "push",
		StartedAt:  time.Now().Add(-time.Minute),
		FinishedAt: time.Now(),
		Log:        log,
	}); err != nil {
		t.Fatal(err)
	}

	got, err := store.RunLog(ctx, "20260101T000000-abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, log) {
		t.Fatalf("log was modified:\nwant %q\ngot  %q", log, got)
	}
}
