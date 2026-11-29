package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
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
// SQLite has no timezone-aware time type and compares text lexicographically,
// so the driver is configured to write time.Time as unix seconds and to read
// them back as time.Time. See timeIntegerParams.
type Store struct {
	client *ent.Client
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	dsn := "file:" + filepath.Join(dir, "renovate.db") +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)" +
		timeIntegerParams
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.SQLite, db)))
	if err := client.Schema.Create(context.Background()); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if err := migrateLegacyTimestamps(db); err != nil {
		_ = client.Close()
		return nil, err
	}

	return &Store{client: client}, nil
}

// timeIntegerParams makes the driver store time.Time as unix seconds and turn
// the integer back into time.Time on read. Without them SQLite keeps times as
// formatted text, which orders by wall clock rather than by instant.
const timeIntegerParams = "&_time_integer_format=unix&_inttotime=true"

// legacyTimeColumns are the timestamp columns older versions wrote as text.
// They are rewritten to unix seconds on startup, because SQLite orders every
// integer before every text value regardless of the instant they represent.
var legacyTimeColumns = []struct {
	table   string
	key     string
	columns []string
}{
	{table: "repos", key: "id", columns: []string{"enabled_at"}},
	{table: "runs", key: "id", columns: []string{"started_at", "finished_at"}},
	{table: "sessions", key: "id", columns: []string{"expires_at", "token_expiry"}},
}

func migrateLegacyTimestamps(db *sql.DB) error {
	for _, legacy := range legacyTimeColumns {
		for _, column := range legacy.columns {
			if err := migrateLegacyColumn(db, legacy.table, legacy.key, column); err != nil {
				return err
			}
		}
	}
	return nil
}

func migrateLegacyColumn(db *sql.DB, table, key, column string) error {
	rows, err := db.Query(fmt.Sprintf(
		"SELECT %s, %s FROM %s WHERE typeof(%s) = 'text'", key, column, table, column))
	if err != nil {
		return fmt.Errorf("read legacy %s.%s: %w", table, column, err)
	}
	defer func() { _ = rows.Close() }()

	type rewrite struct {
		key  any
		unix int64
	}
	var rewrites []rewrite
	for rows.Next() {
		var (
			id    any
			value string
		)
		if err := rows.Scan(&id, &value); err != nil {
			return fmt.Errorf("scan legacy %s.%s: %w", table, column, err)
		}
		parsed, err := parseLegacyTime(value)
		if err != nil {
			return fmt.Errorf("parse legacy %s.%s %q: %w", table, column, value, err)
		}
		rewrites = append(rewrites, rewrite{key: id, unix: parsed.Unix()})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read legacy %s.%s: %w", table, column, err)
	}
	_ = rows.Close()

	for _, item := range rewrites {
		if _, err := db.Exec(fmt.Sprintf(
			"UPDATE %s SET %s = ? WHERE %s = ?", table, column, key), item.unix, item.key); err != nil {
			return fmt.Errorf("rewrite legacy %s.%s: %w", table, column, err)
		}
	}
	return nil
}

func parseLegacyTime(value string) (time.Time, error) {
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999 -0700 MST", // time.Time.String()
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07:00", // modernc.org/sqlite
	} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, errors.New("unknown timestamp format")
}

func (s *Store) Close() error {
	return s.client.Close()
}

func (s *Store) List() []*TrackedRepo {
	rows, err := s.client.Repo.Query().Order(ent.Asc(repo.FieldFullName)).All(context.Background())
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

func (s *Store) Get(fullName string) (*TrackedRepo, bool) {
	row, err := s.client.Repo.Query().Where(repo.FullNameEQ(fullName)).Only(context.Background())
	if err != nil {
		if !ent.IsNotFound(err) {
			logger.Error().Err(err).Str("repo", fullName).Msg("get repository")
		}
		return nil, false
	}
	return toTrackedRepo(row), true
}

func (s *Store) GetByToken(token string) (*TrackedRepo, bool) {
	row, err := s.client.Repo.Query().Where(repo.HookTokenEQ(token)).Only(context.Background())
	if err != nil {
		if !ent.IsNotFound(err) {
			logger.Error().Err(err).Msg("get repository by hook token")
		}
		return nil, false
	}
	return toTrackedRepo(row), true
}

func (s *Store) Put(t *TrackedRepo) error {
	ctx := context.Background()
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

func (s *Store) Delete(fullName string) error {
	_, err := s.client.Repo.Delete().Where(repo.FullNameEQ(fullName)).Exec(context.Background())
	return err
}

// StartRun records a run that is about to execute, so it shows up in the
// history while it is still in progress.
func (s *Store) StartRun(record RunRecord) error {
	_, err := s.client.Run.Create().
		SetID(record.ID).
		SetRepo(record.Repo).
		SetTrigger(record.Trigger).
		SetAttempt(record.Attempt).
		SetStartedAt(record.StartedAt).
		SetExitCode(-1).
		Save(context.Background())
	if err != nil {
		return fmt.Errorf("start run: %w", err)
	}
	return nil
}

// FinishRun stores the outcome and log of a run started with StartRun.
func (s *Store) FinishRun(record RunRecord) error {
	builder := s.client.Run.UpdateOneID(record.ID).
		SetFinishedAt(record.FinishedAt).
		SetExitCode(record.ExitCode).
		SetError(record.Error)
	if len(record.Log) > 0 {
		builder = builder.SetLog(record.Log)
	}
	if err := builder.Exec(context.Background()); err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	return nil
}

// FailStaleRuns marks runs left in progress by a previous process as failed.
func (s *Store) FailStaleRuns() (int, error) {
	n, err := s.client.Run.Update().
		Where(run.FinishedAtIsNil()).
		SetFinishedAt(time.Now()).
		SetExitCode(-1).
		SetError("interrupted by scheduler restart").
		Save(context.Background())
	if err != nil {
		return 0, fmt.Errorf("fail stale runs: %w", err)
	}
	return n, nil
}

// RecentRuns returns the most recent records, newest first, without their logs.
func (s *Store) RecentRuns(limit int) ([]RunRecord, error) {
	return s.recentRuns("", limit)
}

// RunsForRepo returns the most recent records of one repository, newest first,
// without their logs.
func (s *Store) RunsForRepo(fullName string, limit int) ([]RunRecord, error) {
	return s.recentRuns(fullName, limit)
}

func (s *Store) recentRuns(fullName string, limit int) ([]RunRecord, error) {
	query := s.client.Run.Query().
		Select(
			run.FieldID,
			run.FieldRepo,
			run.FieldTrigger,
			run.FieldAttempt,
			run.FieldStartedAt,
			run.FieldFinishedAt,
			run.FieldExitCode,
			run.FieldError,
		).
		Order(ent.Desc(run.FieldStartedAt))
	if fullName != "" {
		query = query.Where(run.RepoEQ(fullName))
	}
	if limit > 0 {
		query = query.Limit(limit)
	}

	rows, err := query.All(context.Background())
	if err != nil {
		return nil, err
	}
	out := make([]RunRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, toRunRecord(row))
	}
	return out, nil
}

func (s *Store) FindRun(id string) (RunRecord, bool) {
	row, err := s.client.Run.Query().Where(run.IDEQ(id)).Only(context.Background())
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
func (s *Store) UpdateRunLog(id string, log []byte) error {
	if err := s.client.Run.UpdateOneID(id).SetLog(log).Exec(context.Background()); err != nil {
		return fmt.Errorf("update run log: %w", err)
	}
	return nil
}

// ReposRunSince returns the repositories with a run that started after t.
func (s *Store) ReposRunSince(t time.Time) (map[string]struct{}, error) {
	rows, err := s.client.Run.Query().
		Select(run.FieldRepo).
		Where(run.StartedAtGT(t)).
		All(context.Background())
	if err != nil {
		return nil, fmt.Errorf("query recent runs: %w", err)
	}
	out := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		out[row.Repo] = struct{}{}
	}
	return out, nil
}

// ReadRunLog returns the last maxLines lines of a run log.
func (s *Store) ReadRunLog(id string, maxLines int) (string, error) {
	row, err := s.client.Run.Query().Select(run.FieldLog).Where(run.IDEQ(id)).Only(context.Background())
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
func (s *Store) LoadSessions() ([]SessionRecord, error) {
	rows, err := s.client.Session.Query().
		Where(session.ExpiresAtGT(time.Now())).
		All(context.Background())
	if err != nil {
		return nil, fmt.Errorf("load sessions: %w", err)
	}
	out := make([]SessionRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, toSessionRecord(row))
	}
	return out, nil
}

func (s *Store) PutSession(record SessionRecord) error {
	_, err := s.client.Session.Create().
		SetID(record.ID).
		SetLogin(record.Login).
		SetCsrfToken(record.CSRF).
		SetExpiresAt(record.Expires).
		SetAccessToken(record.AccessToken).
		SetRefreshToken(record.RefreshToken).
		SetTokenExpiry(record.TokenExpiry).
		Save(context.Background())
	if err != nil {
		return fmt.Errorf("save session: %w", err)
	}
	return nil
}

// UpdateSessionToken stores a refreshed OAuth token. Forgejo rotates the
// refresh token on every use, so the persisted copy has to follow.
func (s *Store) UpdateSessionToken(id string, token *oauthToken) error {
	err := s.client.Session.Update().
		Where(session.IDEQ(id)).
		SetAccessToken(token.AccessToken).
		SetRefreshToken(token.RefreshToken).
		SetTokenExpiry(token.expiry).
		Exec(context.Background())
	if err != nil {
		return fmt.Errorf("update session token: %w", err)
	}
	return nil
}

func (s *Store) DeleteSessions(ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := s.client.Session.Delete().Where(session.IDIn(ids...)).Exec(context.Background())
	if err != nil {
		return fmt.Errorf("delete sessions: %w", err)
	}
	return nil
}

// DeleteExpiredSessions removes sessions whose lifetime has ended.
func (s *Store) DeleteExpiredSessions() error {
	_, err := s.client.Session.Delete().
		Where(session.ExpiresAtLT(time.Now())).
		Exec(context.Background())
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
		EnabledBy:     row.EnabledBy,
		EnabledAt:     row.EnabledAt,
	}
}

func toRunRecord(row *ent.Run) RunRecord {
	record := RunRecord{
		ID:         row.ID,
		Repo:       row.Repo,
		Trigger:    row.Trigger,
		Attempt:    row.Attempt,
		StartedAt:  row.StartedAt,
		FinishedAt: row.FinishedAt,
		ExitCode:   row.ExitCode,
		Error:      row.Error,
		Log:        row.Log,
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
	return time.Now().UTC().Format("20060102T150405") + "-" + randomToken(3)
}
