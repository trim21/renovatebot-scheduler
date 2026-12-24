package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "modernc.org/sqlite"

	"github.com/trim21/renovatebot-scheduler/internal/ent"
	"github.com/trim21/renovatebot-scheduler/internal/ent/repo"
	"github.com/trim21/renovatebot-scheduler/internal/ent/run"
	"github.com/trim21/renovatebot-scheduler/internal/ent/session"
)

// TrackedRepo is a repository whose webhook we manage and whose events trigger Renovate.
type TrackedRepo struct {
	FullName      string
	DefaultBranch string
	HookID        int64
	HookToken     string
	Enabled       bool
	EnabledBy     string
	EnabledAt     time.Time
}

type RunRecord struct {
	ID         string
	Repo       string
	Trigger    string
	Attempt    int
	StartedAt  time.Time
	FinishedAt time.Time
	ExitCode   int
	Error      string
	Log        []byte
	// Running is true while the run is still executing.
	Running bool
}

func (r RunRecord) Duration() time.Duration {
	if r.Running {
		return time.Since(r.StartedAt)
	}
	return r.FinishedAt.Sub(r.StartedAt)
}

func (r RunRecord) Success() bool {
	return r.ExitCode == 0 && r.Error == ""
}

// Store persists tracked repositories and the run history in SQLite.
//
// Timestamps are stored as UTC text in SQLite's datetime format; the driver DSN
// below reads and writes time.Time in UTC so text ordering matches time order.
type Store struct {
	client *ent.Client
	db     *sqlx.DB
}

// The database backend is chosen here and nowhere else: the ent schema and the
// queries built with it are dialect agnostic. Switching to another backend
// means replacing the driver import, dbDriver, dbDialect and the DSN below, and
// keeping raw SQL portable (no backend specific literals).
const (
	dbDriver  = "sqlite"
	dbDialect = dialect.SQLite
)

func OpenStore(ctx context.Context, dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	dsn, err := forceSQLiteTimeParams("file:" + filepath.Join(dir, "scheduler.db") +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(dbDriver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s database: %w", dbDriver, err)
	}

	client := ent.NewClient(ent.Driver(entsql.OpenDB(dbDialect, db)))
	if err := client.Schema.Create(ctx); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if err := migrateLegacyTimestamps(ctx, db); err != nil {
		_ = client.Close()
		return nil, err
	}

	return &Store{client: client, db: sqlx.NewDb(db, dbDriver)}, nil
}

// forceSQLiteTimeParams parses dsn and overrides the driver time parameters so
// timestamps are always UTC text and are parsed back into time.Time.
func forceSQLiteTimeParams(dsn string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", fmt.Errorf("parse sqlite dsn: %w", err)
	}
	q := u.Query()
	q.Set("_time_format", "sqlite")
	q.Set("_timezone", "UTC")
	q.Set("_texttotime", "1")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type legacyTimeColumn struct {
	table  string
	column string
	milli  bool
}

var legacyTimeColumns = []legacyTimeColumn{
	{table: "repos", column: "enabled_at"},
	{table: "runs", column: "started_at"},
	{table: "runs", column: "finished_at"},
	{table: "sessions", column: "expires_at"},
	{table: "sessions", column: "token_expiry"},
	{table: "queues", column: "due_at", milli: true},
	{table: "queues", column: "claimed_at", milli: true},
}

// migrateLegacyTimestamps rewrites timestamps stored as unix integers by older
// versions into the UTC text format the driver reads.
func migrateLegacyTimestamps(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin timestamp migration: %w", err)
	}
	defer tx.Rollback()
	for _, column := range legacyTimeColumns {
		if err := migrateLegacyTimeColumn(ctx, tx, column); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit timestamp migration: %w", err)
	}
	return nil
}

func migrateLegacyTimeColumn(ctx context.Context, tx *sql.Tx, column legacyTimeColumn) error {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(
		"SELECT id, %s FROM %s WHERE typeof(%s) = 'integer'",
		column.column, column.table, column.column))
	if err != nil {
		return fmt.Errorf("read legacy %s.%s: %w", column.table, column.column, err)
	}

	type rewrite struct {
		id any
		at time.Time
	}
	var rewrites []rewrite
	for rows.Next() {
		var (
			id    any
			value int64
		)
		if err := rows.Scan(&id, &value); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan legacy %s.%s: %w", column.table, column.column, err)
		}
		at := time.Time{}
		if value != 0 {
			if column.milli {
				at = time.UnixMilli(value).UTC()
			} else {
				at = time.Unix(value, 0).UTC()
			}
		}
		rewrites = append(rewrites, rewrite{id: id, at: at})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("read legacy %s.%s: %w", column.table, column.column, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy %s.%s rows: %w", column.table, column.column, err)
	}

	for _, item := range rewrites {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(
			"UPDATE %s SET %s = ? WHERE id = ?", column.table, column.column),
			item.at, item.id); err != nil {
			return fmt.Errorf("rewrite legacy %s.%s: %w", column.table, column.column, err)
		}
	}
	return nil
}

func (s *Store) Close() error {
	return s.client.Close()
}

func (s *Store) List(ctx context.Context) []*TrackedRepo {
	rows, err := s.client.Repo.Query().
		Where(repo.EnabledEQ(true)).
		Order(ent.Asc(repo.FieldFullName)).
		All(ctx)
	if err != nil {
		logger.Error().Err(err).Msg("list repositories")
		return nil
	}
	out := make([]*TrackedRepo, 0, len(rows))
	for _, row := range rows {
		out = append(out, toTrackedRepo(row))
	}
	return out
}

func (s *Store) Get(ctx context.Context, fullName string) (*TrackedRepo, bool) {
	row, err := s.client.Repo.Query().
		Where(repo.FullNameEQ(fullName), repo.EnabledEQ(true)).
		Only(ctx)
	if err != nil {
		if !ent.IsNotFound(err) {
			logger.Error().Err(err).Str("repo", fullName).Msg("get repository")
		}
		return nil, false
	}
	return toTrackedRepo(row), true
}

// GetTracked returns a repository whether or not it is enabled. The management
// pages need disabled repositories too, so that they can be enabled again or
// deleted.
func (s *Store) GetTracked(ctx context.Context, fullName string) (*TrackedRepo, bool) {
	row, err := s.client.Repo.Query().
		Where(repo.FullNameEQ(fullName)).
		Only(ctx)
	if err != nil {
		if !ent.IsNotFound(err) {
			logger.Error().Err(err).Str("repo", fullName).Msg("get tracked repository")
		}
		return nil, false
	}
	return toTrackedRepo(row), true
}

// TrackedNames returns the name of every tracked repository, enabled or not.
func (s *Store) TrackedNames(ctx context.Context) map[string]struct{} {
	rows, err := s.client.Repo.Query().Select(repo.FieldFullName).All(ctx)
	if err != nil {
		logger.Error().Err(err).Msg("list tracked repositories")
		return nil
	}
	out := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		out[row.FullName] = struct{}{}
	}
	return out
}

func (s *Store) GetByToken(ctx context.Context, token string) (*TrackedRepo, bool) {
	row, err := s.client.Repo.Query().
		Where(repo.HookTokenEQ(token), repo.EnabledEQ(true)).
		Only(ctx)
	if err != nil {
		if !ent.IsNotFound(err) {
			logger.Error().Err(err).Msg("get repository by hook token")
		}
		return nil, false
	}
	return toTrackedRepo(row), true
}

func (s *Store) Put(ctx context.Context, t *TrackedRepo) error {
	exists, err := s.client.Repo.Query().Where(repo.FullNameEQ(t.FullName)).Exist(ctx)
	if err != nil {
		return fmt.Errorf("look up repository: %w", err)
	}
	if exists {
		return s.client.Repo.Update().
			Where(repo.FullNameEQ(t.FullName)).
			SetDefaultBranch(t.DefaultBranch).
			SetHookID(t.HookID).
			SetHookToken(t.HookToken).
			SetEnabledBy(t.EnabledBy).
			SetEnabledAt(t.EnabledAt).
			SetEnabled(true).
			Exec(ctx)
	}
	_, err = s.client.Repo.Create().
		SetFullName(t.FullName).
		SetDefaultBranch(t.DefaultBranch).
		SetHookID(t.HookID).
		SetHookToken(t.HookToken).
		SetEnabledBy(t.EnabledBy).
		SetEnabledAt(t.EnabledAt).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("create repository: %w", err)
	}
	return nil
}

// Disable stops scheduling a repository while keeping its run history.
func (s *Store) Disable(ctx context.Context, fullName string) error {
	return s.client.Repo.Update().
		Where(repo.FullNameEQ(fullName)).
		SetEnabled(false).
		Exec(ctx)
}

// Delete removes a repository together with its run history.
func (s *Store) Delete(ctx context.Context, fullName string) error {
	_, err := s.client.Repo.Delete().Where(repo.FullNameEQ(fullName)).Exec(ctx)
	return err
}

// StartRun records a run that is about to execute, so it shows up in the
// history while it is still in progress.
func (s *Store) StartRun(ctx context.Context, record RunRecord) error {
	repoID, err := s.repoID(ctx, record.Repo)
	if err != nil {
		return err
	}
	_, err = s.client.Run.Create().
		SetID(record.ID).
		SetRepoID(repoID).
		SetTrigger(record.Trigger).
		SetAttempt(record.Attempt).
		SetStartedAt(record.StartedAt).
		SetExitCode(-1).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("start run: %w", err)
	}
	return nil
}

// FinishRun stores the outcome and log of a run started with StartRun.
func (s *Store) FinishRun(ctx context.Context, record RunRecord) error {
	builder := s.client.Run.UpdateOneID(record.ID).
		SetFinishedAt(record.FinishedAt).
		SetExitCode(record.ExitCode).
		SetError(record.Error)
	if len(record.Log) > 0 {
		builder = builder.SetLog(record.Log)
	}
	if err := builder.Exec(ctx); err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	return nil
}

// FailStaleRuns marks runs left in progress by a previous process as failed.
func (s *Store) FailStaleRuns(ctx context.Context) (int, error) {
	n, err := s.client.Run.Update().
		Where(run.FinishedAtIsNil()).
		SetFinishedAt(time.Now()).
		SetExitCode(-1).
		SetError("interrupted by scheduler restart").
		Save(ctx)
	if err != nil {
		return 0, fmt.Errorf("fail stale runs: %w", err)
	}
	return n, nil
}

// PruneRuns deletes the runs that finished before cutoff. Their log is stored on
// the run row, so it goes with them. Running rows have no finish time and are
// never pruned.
func (s *Store) PruneRuns(ctx context.Context, cutoff time.Time) (int, error) {
	n, err := s.client.Run.Delete().
		Where(run.FinishedAtNotNil(), run.FinishedAtLT(cutoff)).
		Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("prune runs: %w", err)
	}
	return n, nil
}

// RecentRuns returns the most recent records, newest first, without their logs.
func (s *Store) RecentRuns(ctx context.Context, limit int) ([]RunRecord, error) {
	return s.recentRuns(ctx, "", limit)
}

// RunsForRepo returns the most recent records of one repository, newest first,
// without their logs.
func (s *Store) RunsForRepo(ctx context.Context, fullName string, limit int) ([]RunRecord, error) {
	return s.recentRuns(ctx, fullName, limit)
}

func (s *Store) recentRuns(ctx context.Context, fullName string, limit int) ([]RunRecord, error) {
	query := s.client.Run.Query().
		Select(
			run.FieldID,
			run.FieldRepoID,
			run.FieldTrigger,
			run.FieldAttempt,
			run.FieldStartedAt,
			run.FieldFinishedAt,
			run.FieldExitCode,
			run.FieldError,
		).
		WithRepo().
		Order(ent.Desc(run.FieldStartedAt))
	if fullName != "" {
		query = query.Where(run.HasRepoWith(repo.FullNameEQ(fullName)))
	}
	if limit > 0 {
		query = query.Limit(limit)
	}

	rows, err := query.All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]RunRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, toRunRecord(row))
	}
	return out, nil
}

func (s *Store) FindRun(ctx context.Context, id string) (RunRecord, bool) {
	row, err := s.client.Run.Query().Where(run.IDEQ(id)).WithRepo().Only(ctx)
	if err != nil {
		if !ent.IsNotFound(err) {
			logger.Error().Err(err).Str("run", id).Msg("find run")
		}
		return RunRecord{}, false
	}
	return toRunRecord(row), true
}

// UpdateRunLog stores the log captured so far for a run that is still in
// progress.
func (s *Store) UpdateRunLog(ctx context.Context, id string, log []byte) error {
	if err := s.client.Run.UpdateOneID(id).SetLog(log).Exec(ctx); err != nil {
		return fmt.Errorf("update run log: %w", err)
	}
	return nil
}

// ReposRunSince returns the repositories with a run that started after t.
func (s *Store) ReposRunSince(ctx context.Context, t time.Time) (map[string]struct{}, error) {
	rows, err := s.client.Run.Query().
		Select(run.FieldID, run.FieldRepoID).
		Where(run.StartedAtGT(t)).
		WithRepo().
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("query recent runs: %w", err)
	}
	out := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if row.Edges.Repo != nil {
			out[row.Edges.Repo.FullName] = struct{}{}
		}
	}
	return out, nil
}

// RepoWithLastRun is one tracked repository with the finish time of its latest
// completed run. LastRun is zero for a repository that never finished a run.
type RepoWithLastRun struct {
	FullName      string       `db:"full_name"`
	DefaultBranch string       `db:"default_branch"`
	LastRun       sql.NullTime `db:"last_run"`
}

// ReposWithLastRun returns the enabled repositories with their latest
// completed run in one query, ordered by repository name.
func (s *Store) ReposWithLastRun(ctx context.Context) ([]RepoWithLastRun, error) {
	var out []RepoWithLastRun
	err := s.db.SelectContext(ctx, &out, `
		SELECT repos.full_name, repos.default_branch, MAX(runs.finished_at) AS last_run
		FROM repos
		LEFT JOIN runs ON runs.repo_id = repos.id
		WHERE repos.enabled
		GROUP BY repos.full_name, repos.default_branch
		ORDER BY repos.full_name`)
	if err != nil {
		return nil, fmt.Errorf("query repositories with last run: %w", err)
	}
	return out, nil
}

// RunLog returns the stored log of a run exactly as captured.
func (s *Store) RunLog(ctx context.Context, id string) ([]byte, error) {
	row, err := s.client.Run.Query().Select(run.FieldLog).Where(run.IDEQ(id)).Only(ctx)
	if err != nil {
		return nil, err
	}
	return row.Log, nil
}

// ReadRunLog returns the last maxLines lines of a run log.
func (s *Store) ReadRunLog(ctx context.Context, id string, maxLines int) (string, error) {
	row, err := s.client.Run.Query().Select(run.FieldLog).Where(run.IDEQ(id)).Only(ctx)
	if err != nil {
		return "", err
	}
	return lastLines(row.Log, maxLines), nil
}

// SessionRecord is a persisted browser session together with the OAuth token
// that lets the server act on behalf of its user.
type SessionRecord struct {
	ID           string
	Login        string
	CSRF         string
	Expires      time.Time
	AccessToken  string
	RefreshToken string
	TokenExpiry  time.Time
}

func toSessionRecord(row *ent.Session) SessionRecord {
	return SessionRecord{
		ID:           row.ID,
		Login:        row.Login,
		CSRF:         row.CsrfToken,
		Expires:      row.ExpiresAt,
		AccessToken:  row.AccessToken,
		RefreshToken: row.RefreshToken,
		TokenExpiry:  row.TokenExpiry,
	}
}

// LoadSessions returns the stored sessions that have not expired yet.
func (s *Store) LoadSessions(ctx context.Context) ([]SessionRecord, error) {
	rows, err := s.client.Session.Query().
		Where(session.ExpiresAtGT(time.Now())).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("load sessions: %w", err)
	}
	out := make([]SessionRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, toSessionRecord(row))
	}
	return out, nil
}

func (s *Store) PutSession(ctx context.Context, record SessionRecord) error {
	_, err := s.client.Session.Create().
		SetID(record.ID).
		SetLogin(record.Login).
		SetCsrfToken(record.CSRF).
		SetExpiresAt(record.Expires).
		SetAccessToken(record.AccessToken).
		SetRefreshToken(record.RefreshToken).
		SetTokenExpiry(record.TokenExpiry).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("save session: %w", err)
	}
	return nil
}

// UpdateSessionToken stores a refreshed OAuth token. Forgejo rotates the
// refresh token on every use, so the persisted copy has to follow.
func (s *Store) UpdateSessionToken(ctx context.Context, id string, token *oauthToken) error {
	err := s.client.Session.Update().
		Where(session.IDEQ(id)).
		SetAccessToken(token.AccessToken).
		SetRefreshToken(token.RefreshToken).
		SetTokenExpiry(token.expiry).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("update session token: %w", err)
	}
	return nil
}

func (s *Store) DeleteSessions(ctx context.Context, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.client.Session.Delete().Where(session.IDIn(ids...)).Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete sessions: %w", err)
	}
	return nil
}

// DeleteExpiredSessions removes sessions whose lifetime has ended.
func (s *Store) DeleteExpiredSessions(ctx context.Context) error {
	_, err := s.client.Session.Delete().
		Where(session.ExpiresAtLT(time.Now())).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete expired sessions: %w", err)
	}
	return nil
}

func toTrackedRepo(row *ent.Repo) *TrackedRepo {
	return &TrackedRepo{
		FullName:      row.FullName,
		DefaultBranch: row.DefaultBranch,
		HookID:        row.HookID,
		HookToken:     row.HookToken,
		Enabled:       row.Enabled,
		EnabledBy:     row.EnabledBy,
		EnabledAt:     row.EnabledAt,
	}
}

func toRunRecord(row *ent.Run) RunRecord {
	record := RunRecord{
		ID:         row.ID,
		Trigger:    row.Trigger,
		Attempt:    row.Attempt,
		StartedAt:  row.StartedAt,
		FinishedAt: row.FinishedAt,
		ExitCode:   row.ExitCode,
		Error:      row.Error,
		Log:        row.Log,
	}
	if row.Edges.Repo != nil {
		record.Repo = row.Edges.Repo.FullName
	}
	record.Running = row.FinishedAt.IsZero()
	return record
}

func lastLines(data []byte, maxLines int) string {
	text := strings.TrimRight(string(data), "\n")
	if maxLines <= 0 || text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

func randomToken(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Sprintf("read random bytes: %v", err))
	}
	return hex.EncodeToString(buf)
}

func newRunID() string {
	return uuid.Must(uuid.NewV7()).String()
}
