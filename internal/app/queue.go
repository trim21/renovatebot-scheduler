package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/trim21/renovatebot-scheduler/internal/ent"
	"github.com/trim21/renovatebot-scheduler/internal/ent/queue"
	"github.com/trim21/renovatebot-scheduler/internal/ent/repo"
	"github.com/trim21/renovatebot-scheduler/internal/ent/types"
)

// QueueEntry is one pending run waiting for a scheduler instance to pick it up.
type QueueEntry struct {
	ID            int
	Repo          string
	DefaultBranch string
	Trigger       string
	// SHA is the commit the run reports its status on. Empty means the default
	// branch head at the time the run starts.
	SHA   string
	DueAt time.Time
	Rerun bool
}

// QueueState is the queue state of one repository: pending when it waits for a
// free slot, running while an instance owns it.
type QueueState struct {
	Trigger string
	Running bool
	Rerun   bool
}

// ScheduleRun records that repo needs a run. The repository keeps a single
// queue row: a pending row moves its due time and trigger, a row that is
// already running is marked for one more run afterwards. A non-empty sha is
// the commit the run reports its status on; an empty one keeps the sha already
// queued, so a push event is not forgotten by a later manual or scheduled one.
func (s *Store) ScheduleRun(ctx context.Context, fullName, trigger, sha string, dueAt time.Time) error {
	repoID, err := s.repoID(ctx, fullName)
	if err != nil {
		return err
	}

	var errUpdate error
	for attempt := 0; attempt < 2; attempt++ {
		n, err := s.updateQueue(ctx, repoID, trigger, sha, dueAt)
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		// A concurrent insert of the same repository is the only way to get
		// here twice: the unique repo_id makes one of the inserts fail, and
		// the retry then takes the update path.
		_, err = s.client.Queue.Create().
			SetRepoID(repoID).
			SetTrigger(trigger).
			SetSha(sha).
			SetDueAt(types.UnixMilli(dueAt)).
			SetClaimedAt(types.UnixMilli{}).
			Save(ctx)
		if err != nil {
			errUpdate = err
			continue
		}
		return nil
	}
	return fmt.Errorf("queue run for %s: %w", fullName, errUpdate)
}

func (s *Store) updateQueue(ctx context.Context, repoID int, trigger, sha string, dueAt time.Time) (int, error) {
	pending := s.client.Queue.Update().
		Where(queue.RepoIDEQ(repoID), queue.ClaimedByEQ("")).
		SetDueAt(types.UnixMilli(dueAt))
	running := s.client.Queue.Update().
		Where(queue.RepoIDEQ(repoID), queue.ClaimedByNEQ("")).
		SetRerun(true)
	if trigger != "" {
		pending = pending.SetTrigger(trigger)
		running = running.SetTrigger(trigger)
	}
	if sha != "" {
		pending = pending.SetSha(sha)
		running = running.SetSha(sha)
	}

	pendingCount, err := pending.Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("update pending run: %w", err)
	}
	runningCount, err := running.Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("mark running run for a rerun: %w", err)
	}
	return pendingCount + runningCount, nil
}

// ClaimDue claims up to limit due queue rows for this instance. A row is
// claimed with a conditional update, so two instances never run the same row.
func (s *Store) ClaimDue(ctx context.Context, instance string, limit int) ([]QueueEntry, error) {
	now := time.Now()
	rows, err := s.client.Queue.Query().
		Where(queue.ClaimedByEQ(""), queue.DueAtLTE(types.UnixMilli(now))).
		Order(ent.Asc(queue.FieldDueAt)).
		Limit(limit).
		WithRepo().
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query due runs: %w", err)
	}

	claimed := make([]QueueEntry, 0, len(rows))
	for _, row := range rows {
		n, err := s.client.Queue.Update().
			Where(queue.IDEQ(row.ID), queue.ClaimedByEQ("")).
			SetClaimedBy(instance).
			SetClaimedAt(types.UnixMilli(now)).
			Save(ctx)
		if err != nil {
			return claimed, fmt.Errorf("claim pending run: %w", err)
		}
		if n == 0 {
			continue
		}
		entry := QueueEntry{
			ID:      row.ID,
			Trigger: row.Trigger,
			SHA:     row.Sha,
			DueAt:   row.DueAt.Time(),
			Rerun:   row.Rerun,
		}
		if row.Edges.Repo != nil {
			entry.Repo = row.Edges.Repo.FullName
			entry.DefaultBranch = row.Edges.Repo.DefaultBranch
		}
		claimed = append(claimed, entry)
	}
	return claimed, nil
}

// Heartbeat renews the claim of a running row so that a live instance keeps
// it while a crashed one loses it to ReclaimStaleClaims.
func (s *Store) Heartbeat(ctx context.Context, id int, instance string) error {
	_, err := s.client.Queue.Update().
		Where(queue.IDEQ(id), queue.ClaimedByEQ(instance)).
		SetClaimedAt(types.UnixMilli(time.Now())).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("heartbeat pending run: %w", err)
	}
	return nil
}

// FinishQueue drops a finished row, or re-arms it when an event arrived while
// it was running.
func (s *Store) FinishQueue(ctx context.Context, id int, instance string) error {
	n, err := s.client.Queue.Delete().
		Where(queue.IDEQ(id), queue.ClaimedByEQ(instance), queue.RerunEQ(false)).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete finished run: %w", err)
	}
	if n > 0 {
		return nil
	}
	_, err = s.client.Queue.Update().
		Where(queue.IDEQ(id), queue.ClaimedByEQ(instance)).
		SetClaimedBy("").
		SetClaimedAt(types.UnixMilli{}).
		SetRerun(false).
		SetDueAt(types.UnixMilli(time.Now())).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("re-arm pending run: %w", err)
	}
	return nil
}

// ReleaseQueue clears the claim of a row without consuming it, so it runs
// again later. Used when the instance is shutting down mid-run.
func (s *Store) ReleaseQueue(ctx context.Context, id int, instance string) error {
	_, err := s.client.Queue.Update().
		Where(queue.IDEQ(id), queue.ClaimedByEQ(instance)).
		SetClaimedBy("").
		SetClaimedAt(types.UnixMilli{}).
		SetDueAt(types.UnixMilli(time.Now())).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("release pending run: %w", err)
	}
	return nil
}

// ReleaseClaims hands every row claimed by this instance back to the queue.
func (s *Store) ReleaseClaims(ctx context.Context, instance string) (int, error) {
	n, err := s.client.Queue.Update().
		Where(queue.ClaimedByEQ(instance)).
		SetClaimedBy("").
		SetClaimedAt(types.UnixMilli{}).
		Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("release claims: %w", err)
	}
	return n, nil
}

// ReclaimStaleClaims frees rows whose owner stopped sending heartbeats, which
// is how a crashed instance's work returns to the queue.
func (s *Store) ReclaimStaleClaims(ctx context.Context, before time.Time) (int, error) {
	n, err := s.client.Queue.Update().
		Where(queue.ClaimedByNEQ(""), queue.ClaimedAtLT(types.UnixMilli(before))).
		SetClaimedBy("").
		SetClaimedAt(types.UnixMilli{}).
		Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("reclaim stale claims: %w", err)
	}
	return n, nil
}

// NextDue returns the earliest due time among pending rows.
func (s *Store) NextDue(ctx context.Context) (time.Time, bool, error) {
	row, err := s.client.Queue.Query().
		Where(queue.ClaimedByEQ("")).
		Order(ent.Asc(queue.FieldDueAt)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, fmt.Errorf("query next due run: %w", err)
	}
	return row.DueAt.Time(), true, nil
}

// QueueStates returns the queue state of every repository that has one.
func (s *Store) QueueStates(ctx context.Context) (map[string]QueueState, error) {
	rows, err := s.client.Queue.Query().WithRepo().All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query queue states: %w", err)
	}
	out := make(map[string]QueueState, len(rows))
	for _, row := range rows {
		if row.Edges.Repo == nil {
			continue
		}
		out[row.Edges.Repo.FullName] = QueueState{
			Trigger: row.Trigger,
			Running: row.ClaimedBy != "",
			Rerun:   row.Rerun,
		}
	}
	return out, nil
}

// ClearQueue drops the pending run of a repository, if any.
func (s *Store) ClearQueue(ctx context.Context, fullName string) error {
	repoID, err := s.repoID(ctx, fullName)
	if err != nil {
		if errors.Is(err, errRepoNotFound) {
			return nil
		}
		return err
	}
	if _, err := s.client.Queue.Delete().Where(queue.RepoIDEQ(repoID)).Exec(ctx); err != nil {
		return fmt.Errorf("clear pending run: %w", err)
	}
	return nil
}

func (s *Store) repoID(ctx context.Context, fullName string) (int, error) {
	row, err := s.client.Repo.Query().
		Select(repo.FieldID).
		Where(repo.FullNameEQ(fullName)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return 0, errRepoNotFound
		}
		return 0, fmt.Errorf("look up repository %q: %w", fullName, err)
	}
	return row.ID, nil
}

var errRepoNotFound = errors.New("repository not found")
