package app

import (
	"context"
	"testing"
	"time"
)

func TestStoreQueueDeduplicates(t *testing.T) {
	store, err := OpenStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	putRepo(t, store, "owner/repo")
	ctx := context.Background()
	now := time.Now()

	if err := store.ScheduleRun(ctx, "owner/repo", "push", "", now); err != nil {
		t.Fatal(err)
	}
	if err := store.ScheduleRun(ctx, "owner/repo", "pull_request", "", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	states, err := store.QueueStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("expected a single queue row, got %+v", states)
	}
	state := states["owner/repo"]
	if state.Trigger != "pull_request" || state.Running {
		t.Fatalf("unexpected queue state: %+v", state)
	}

	due, ok, err := store.NextDue(ctx)
	if err != nil || !ok {
		t.Fatalf("expected a due time, got %v (found %v, err %v)", due, ok, err)
	}
	if !due.Equal(now.Add(time.Minute).Truncate(time.Millisecond)) {
		t.Fatalf("the queue row kept the old due time: %v", due)
	}
}

func TestStoreClaimDue(t *testing.T) {
	store, err := OpenStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	putRepo(t, store, "owner/repo")
	ctx := context.Background()
	now := time.Now()

	// Not due yet.
	if err := store.ScheduleRun(ctx, "owner/repo", "push", "", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimDue(ctx, "instance-a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 0 {
		t.Fatalf("a run that is not due was claimed: %+v", claimed)
	}

	// ScheduleRun with an earlier due time makes it due now.
	if err := store.ScheduleRun(ctx, "owner/repo", "push", "", now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	claimed, err = store.ClaimDue(ctx, "instance-a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].Repo != "owner/repo" || claimed[0].Trigger != "push" {
		t.Fatalf("unexpected claim: %+v", claimed)
	}

	// Another instance cannot claim the same row.
	other, err := store.ClaimDue(ctx, "instance-b", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(other) != 0 {
		t.Fatalf("the same run was claimed twice: %+v", other)
	}

	// An event during the run marks it for exactly one more run.
	if err := store.ScheduleRun(ctx, "owner/repo", "push", "", now); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishQueue(ctx, claimed[0].ID, "instance-a"); err != nil {
		t.Fatal(err)
	}
	states, err := store.QueueStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state, ok := states["owner/repo"]
	if !ok || state.Running {
		t.Fatalf("the queued follow-up run was lost: %+v", state)
	}
	if _, ok, err := store.NextDue(ctx); err != nil || !ok {
		t.Fatalf("the follow-up run is not due: found %v (err %v)", ok, err)
	}
}

func TestStoreFinishQueueDeletesRow(t *testing.T) {
	store, err := OpenStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	putRepo(t, store, "owner/repo")
	ctx := context.Background()
	if err := store.ScheduleRun(ctx, "owner/repo", "push", "", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimDue(ctx, "instance-a", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 {
		t.Fatalf("expected one claimed run, got %+v", claimed)
	}
	if err := store.FinishQueue(ctx, claimed[0].ID, "instance-a"); err != nil {
		t.Fatal(err)
	}
	states, err := store.QueueStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 0 {
		t.Fatalf("finished run is still queued: %+v", states)
	}
}

func TestStoreReclaimsStaleClaims(t *testing.T) {
	store, err := OpenStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	putRepo(t, store, "owner/repo")
	ctx := context.Background()
	if err := store.ScheduleRun(ctx, "owner/repo", "push", "", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	claimed, err := store.ClaimDue(ctx, "instance-a", 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("expected one claimed run, got %+v (err %v)", claimed, err)
	}

	// A live claim is not reclaimed.
	n, err := store.ReclaimStaleClaims(ctx, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("a fresh claim was reclaimed: %d", n)
	}

	// A claim whose owner stopped heartbeating is.
	n, err = store.ReclaimStaleClaims(ctx, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expected the stale claim to be reclaimed, got %d", n)
	}
	states, err := store.QueueStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state := states["owner/repo"]; state.Running {
		t.Fatalf("reclaimed run is still owned by an instance: %+v", state)
	}
}

func TestStoreClearQueue(t *testing.T) {
	store, err := OpenStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	putRepo(t, store, "owner/repo")
	ctx := context.Background()
	if err := store.ScheduleRun(ctx, "owner/repo", "push", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.ClearQueue(ctx, "owner/repo"); err != nil {
		t.Fatal(err)
	}
	states, err := store.QueueStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 0 {
		t.Fatalf("the pending run was not cleared: %+v", states)
	}
	// Clearing an unknown repository is not an error.
	if err := store.ClearQueue(ctx, "owner/missing"); err != nil {
		t.Fatalf("clearing an unknown repository failed: %v", err)
	}
}

func TestStoreDeletingRepoDropsQueue(t *testing.T) {
	store, err := OpenStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	putRepo(t, store, "owner/repo")
	ctx := context.Background()
	if err := store.ScheduleRun(ctx, "owner/repo", "push", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(context.Background(), "owner/repo"); err != nil {
		t.Fatal(err)
	}
	states, err := store.QueueStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 0 {
		t.Fatalf("deleting the repository left a pending run: %+v", states)
	}
}
