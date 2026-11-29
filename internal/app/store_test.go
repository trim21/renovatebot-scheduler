package app

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreRepositories(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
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
	if err := store.Put(repo); err != nil {
		t.Fatal(err)
	}

	got, ok := store.Get("owner/repo")
	if !ok || got.HookID != 42 || got.HookToken != "token-1" {
		t.Fatalf("unexpected repo: %+v (found %v)", got, ok)
	}
	if byToken, ok := store.GetByToken("token-1"); !ok || byToken.FullName != "owner/repo" {
		t.Fatalf("unexpected lookup by token: %+v (found %v)", byToken, ok)
	}
	if _, ok := store.GetByToken("missing"); ok {
		t.Fatal("unknown token found")
	}

	repo.HookID = 43
	repo.HookToken = "token-2"
	if err := store.Put(repo); err != nil {
		t.Fatal(err)
	}
	if updated, _ := store.Get("owner/repo"); updated.HookID != 43 || updated.HookToken != "token-2" {
		t.Fatalf("update was not persisted: %+v", updated)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	list := reopened.List()
	if len(list) != 1 || list[0].FullName != "owner/repo" {
		t.Fatalf("repos were not persisted: %+v", list)
	}
	if err := reopened.Delete("owner/repo"); err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Get("owner/repo"); ok {
		t.Fatal("repo still present after delete")
	}
	if err := reopened.Delete("owner/repo"); err != nil {
		t.Fatal(err)
	}
}

func TestStoreRunsForRepo(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	base := time.Now().UTC().Truncate(time.Second)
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

	got, err := store.RunsForRepo("owner/a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "run-3" || got[1].ID != "run-1" {
		t.Fatalf("unexpected runs for owner/a: %+v", got)
	}

	none, err := store.RunsForRepo("owner/unknown", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("expected no runs for an unknown repository, got %+v", none)
	}
}

func TestStoreRuns(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	base := time.Now().UTC().Truncate(time.Second)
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

	recent, err := store.RecentRuns(2)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 2 || recent[0].ID != "run-4" || recent[1].ID != "run-3" {
		t.Fatalf("unexpected recent runs: %+v", recent)
	}
	if recent[0].Log != nil {
		t.Fatal("RecentRuns should not load log bodies")
	}

	found, ok := store.FindRun("run-1")
	if !ok || found.ExitCode != 1 || len(found.Log) == 0 {
		t.Fatalf("unexpected run: %+v (found %v)", found, ok)
	}
	if _, ok := store.FindRun("nope"); ok {
		t.Fatal("unknown run found")
	}

	text, err := store.ReadRunLog("run-1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if text != "line-1\nline-2" {
		t.Fatalf("unexpected log tail: %q", text)
	}
	if _, err := store.ReadRunLog("nope", 10); err == nil {
		t.Fatal("missing run log did not return an error")
	}
}

func recordRun(store *Store, record RunRecord) error {
	if err := store.StartRun(record); err != nil {
		return err
	}
	return store.FinishRun(record)
}

func TestStoreRunningRun(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	start := time.Now().UTC().Truncate(time.Second)
	if err := store.StartRun(RunRecord{
		ID:        "run-live",
		Repo:      "owner/repo",
		Trigger:   "push",
		Attempt:   1,
		StartedAt: start,
	}); err != nil {
		t.Fatal(err)
	}

	record, ok := store.FindRun("run-live")
	if !ok || !record.Running {
		t.Fatalf("expected a running record, got %+v (found %v)", record, ok)
	}
	if !record.FinishedAt.IsZero() {
		t.Fatalf("running record has finished_at set: %v", record.FinishedAt)
	}

	runs, err := store.RecentRuns(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || !runs[0].Running {
		t.Fatalf("expected the running run in the list, got %+v", runs)
	}

	if err := store.UpdateRunLog("run-live", []byte("partial output\n")); err != nil {
		t.Fatal(err)
	}
	text, err := store.ReadRunLog("run-live", 10)
	if err != nil {
		t.Fatal(err)
	}
	if text != "partial output" {
		t.Fatalf("unexpected in-progress log: %q", text)
	}

	n, err := store.FailStaleRuns()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected 1 stale run, got %d", n)
	}
	record, _ = store.FindRun("run-live")
	if record.Running || !strings.Contains(record.Error, "interrupted") {
		t.Fatalf("stale run not marked interrupted: %+v", record)
	}

	if err := store.StartRun(RunRecord{ID: "run-done", Repo: "owner/repo", StartedAt: start}); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishRun(RunRecord{
		ID:         "run-done",
		FinishedAt: start.Add(time.Minute),
		ExitCode:   0,
		Log:        []byte("done\n"),
	}); err != nil {
		t.Fatal(err)
	}
	record, _ = store.FindRun("run-done")
	if record.Running || record.ExitCode != 0 || record.Duration() != time.Minute {
		t.Fatalf("unexpected finished record: %+v", record)
	}
	if text, err := store.ReadRunLog("run-done", 10); err != nil || text != "done" {
		t.Fatalf("unexpected finished log: %q (err %v)", text, err)
	}
}

// started_at is stored as text and ordered lexicographically, so timestamps
// written in different zones must still sort by instant.
func TestStoreRunOrderIgnoresTimeZone(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	base := time.Now().UTC().Truncate(time.Second)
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

	records, err := store.RecentRuns(10)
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
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	now := time.Now().In(time.FixedZone("JST", 9*3600))
	for _, record := range []SessionRecord{
		{ID: "expired", Login: "alice", CSRF: "a", Expires: now.Add(-time.Minute)},
		{ID: "live", Login: "bob", CSRF: "b", Expires: now.Add(time.Hour)},
	} {
		if err := store.PutSession(record); err != nil {
			t.Fatal(err)
		}
	}

	records, err := store.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].ID != "live" {
		t.Fatalf("expected only the live session, got %+v", records)
	}
}

// Older versions stored timestamps as formatted text. Opening such a database
// has to rewrite them to unix seconds before anything reads the columns.
func TestStoreMigratesLegacyTextTimestamps(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now().UTC().Truncate(time.Second)
	finish := start.Add(time.Minute)
	if err := store.Put(&TrackedRepo{
		FullName: "owner/repo", DefaultBranch: "main", HookID: 1, HookToken: "tk",
		EnabledBy: "alice", EnabledAt: start,
	}); err != nil {
		t.Fatal(err)
	}
	if err := recordRun(store, RunRecord{ID: "run-1", Repo: "owner/repo", StartedAt: start, FinishedAt: finish}); err != nil {
		t.Fatal(err)
	}
	// A later run stays in the integer form, so only a migrated text row can
	// make RecentRuns return the wrong order: SQLite sorts every integer
	// before every text value.
	later := start.Add(48 * time.Hour)
	if err := recordRun(store, RunRecord{ID: "run-2", Repo: "owner/repo", StartedAt: later, FinishedAt: later.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutSession(SessionRecord{
		ID: "s1", Login: "alice", CSRF: "c",
		Expires: start.Add(24 * time.Hour), TokenExpiry: finish,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "renovate.db"))
	if err != nil {
		t.Fatal(err)
	}
	// time.Time.String() as written by earlier releases.
	goString := func(t time.Time) string { return t.Format("2006-01-02 15:04:05.999999999 -0700 MST") }
	// A time carrying a non-UTC offset.
	offset := finish.In(time.FixedZone("CST", 8*3600)).Format(time.RFC3339Nano)
	for _, stmt := range []string{
		"UPDATE runs SET started_at = ?, finished_at = ? WHERE id = 'run-1'",
		"UPDATE repos SET enabled_at = ?",
		"UPDATE sessions SET expires_at = ?, token_expiry = ?",
	} {
		var args []any
		switch stmt {
		case "UPDATE runs SET started_at = ?, finished_at = ? WHERE id = 'run-1'":
			args = []any{goString(start), offset}
		case "UPDATE repos SET enabled_at = ?":
			args = []any{goString(start)}
		default:
			args = []any{goString(start.Add(24 * time.Hour)), offset}
		}
		if _, err := db.Exec(stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	runs, err := reopened.RecentRuns(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].ID != "run-2" || runs[1].ID != "run-1" {
		t.Fatalf("runs are not ordered by instant: %+v", runs)
	}
	if !runs[1].StartedAt.Equal(start) || !runs[1].FinishedAt.Equal(finish) || runs[1].Running {
		t.Fatalf("run timestamps were not migrated: %+v", runs[1])
	}
	repos := reopened.List()
	if len(repos) != 1 || !repos[0].EnabledAt.Equal(start) {
		t.Fatalf("repository timestamp was not migrated: %+v", repos)
	}
	sessions, err := reopened.LoadSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || !sessions[0].Expires.Equal(start.Add(24*time.Hour)) || !sessions[0].TokenExpiry.Equal(finish) {
		t.Fatalf("session timestamps were not migrated: %+v", sessions)
	}
}
