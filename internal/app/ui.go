package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

type Server struct {
	cfg     *Config
	store   *Store
	forgejo *ForgejoClient
	auth    *Auth
	sched   *Scheduler
	dedupe  *deliveryCache
	botUser string
	tmpl    *template.Template
}

func NewServer(cfg *Config, store *Store, forgejo *ForgejoClient, auth *Auth, sched *Scheduler, botUser string) *Server {
	return &Server{
		cfg:     cfg,
		store:   store,
		forgejo: forgejo,
		auth:    auth,
		sched:   sched,
		dedupe:  newDeliveryCache(10*time.Minute, 4096),
		botUser: botUser,
		tmpl:    newTemplates(),
	}
}

func (s *Server) Handler() http.Handler {
	mux := chi.NewRouter()
	mux.Get("/", s.handleIndex)
	mux.Get("/repos", s.handleRepos)
	mux.Get("/repos/{owner}/{name}", s.handleRepo)
	mux.Get("/login", s.auth.handleLogin)
	mux.Get("/oauth/callback", s.auth.handleCallback)
	mux.Post("/logout", s.auth.handleLogout)
	mux.Post("/repos/enable", s.handleEnable)
	mux.Post("/repos/disable", s.handleDisable)
	mux.Post("/repos/delete", s.handleDelete)
	mux.Post("/repos/run", s.handleRun)
	mux.Get("/runs", s.handleRuns)
	mux.Get("/runs/{id}", s.handleRunDetail)
	mux.Get("/runs/{id}/log.txt", s.handleRunLogDownload)
	mux.Handle("/static/*", staticHandler())
	mux.Get("/api/status", s.handleStatusAPI)
	mux.Get("/api/runs/{id}/log", s.handleRunLogAPI)
	mux.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = fmt.Fprintln(w, "ok")
	})
	mux.Post("/webhook/{token}", s.handleWebhook)
	return mux
}

var templateFuncs = template.FuncMap{
	"fmtTime": func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.Local().Format("2006-01-02 15:04:05")
	},
	"fmtDuration": func(d time.Duration) string {
		return d.Round(time.Second).String()
	},
	"repoURL": repoURL,
}

// repoURL is the management page of a repository; the route keeps owner and
// name as separate segments.
func repoURL(fullName string) string {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok {
		return "/repos/" + url.PathEscape(fullName)
	}
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
}

type repoRow struct {
	FullName      string
	DefaultBranch string
	Status        RepoStatus
	LastRun       time.Time
	// Tracked is set on the browse page for repositories that are tracked but
	// disabled, so they get a link to their management page.
	Tracked bool
}

// WorkerState is the scheduling state of one repository.
type WorkerState string

const (
	WorkerStateIdle    WorkerState = "idle"
	WorkerStateQueued  WorkerState = "queued"
	WorkerStateRunning WorkerState = "running"
)

// RepoStatus is the scheduling state of one repository, derived from the queue
// table so that it is the same in every scheduler instance and after a restart.
type RepoStatus struct {
	Repo    string
	State   WorkerState
	Queued  int
	Trigger string
}

// repoStatuses reads the queue state of every repository that has pending
// work. Repositories without a queue row are idle.
func (s *Server) repoStatuses(ctx context.Context) (map[string]RepoStatus, error) {
	states, err := s.store.QueueStates(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]RepoStatus, len(states))
	for name, state := range states {
		status := RepoStatus{Repo: name, State: WorkerStateQueued, Trigger: state.Trigger}
		if state.Running {
			status.State = WorkerStateRunning
			if state.Rerun {
				status.Queued = 1
			}
		}
		out[name] = status
	}
	return out, nil
}

type pageData struct {
	Login      string
	CSRF       string
	Error      string
	RepoFilter string
	Enabled    []repoRow
	Other      []repoRow
	Runs       []RunRecord
	Run        *RunRecord
	Log        string
}

// repoPage is the data of the per-repository page.
type repoPage struct {
	Login  string
	CSRF   string
	Error  string
	Repo   *TrackedRepo
	Status RepoStatus
	Runs   []RunRecord
}

func (s *Server) session(r *http.Request) *Session {
	return s.auth.session(r)
}

func (s *Server) requireSession(w http.ResponseWriter, r *http.Request) (*Session, bool) {
	sess := s.session(r)
	if sess == nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return nil, false
	}
	return sess, true
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		logger.Error().Err(err).Str("template", name).Msg("render template")
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta charset="utf-8"><title>Error</title></head><body><h1>%d</h1><p>%s</p><p><a href="/">Back</a></p></body></html>`,
		status, template.HTMLEscapeString(message))
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	sess := s.session(r)
	if sess == nil {
		s.render(w, "login", pageData{})
		return
	}

	data := pageData{Login: sess.Login, CSRF: sess.CSRF}
	repos, err := s.store.ReposWithLastRun(r.Context())
	if err != nil {
		logger.Error().Err(err).Msg("load repositories with their last run")
	}
	statuses, err := s.repoStatuses(r.Context())
	if err != nil {
		logger.Error().Err(err).Msg("load repository states")
	}
	for _, repo := range repos {
		status, ok := statuses[repo.FullName]
		if !ok {
			status = RepoStatus{Repo: repo.FullName, State: WorkerStateIdle}
		}
		data.Enabled = append(data.Enabled, repoRow{
			FullName:      repo.FullName,
			DefaultBranch: repo.DefaultBranch,
			Status:        status,
			LastRun:       repo.LastRun.Time(),
		})
	}
	sort.Slice(data.Enabled, func(i, j int) bool { return data.Enabled[i].FullName < data.Enabled[j].FullName })

	s.render(w, "index", data)
}

// handleRepos lists the repositories the signed-in user administers. It is a
// separate page because it is the only view that calls Forgejo with the user's
// OAuth token, and that call is slow for accounts with many repositories.
func (s *Server) handleRepos(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.requireSession(w, r)
	if !ok {
		return
	}

	data := pageData{Login: sess.Login, CSRF: sess.CSRF}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	token, err := sess.accessToken(ctx, s.auth)
	if errors.Is(err, errSessionExpired) {
		s.logout(w, r)
		return
	}
	if err != nil {
		data.Error = "Could not authenticate with Forgejo: " + err.Error()
		s.render(w, "repos", data)
		return
	}

	visible, err := s.forgejo.ListRepos(ctx, token)
	if err != nil {
		data.Error = "Could not list repositories: " + err.Error()
		s.render(w, "repos", data)
		return
	}

	enabled := make(map[string]bool, len(data.Enabled))
	for _, repo := range s.store.List(ctx) {
		enabled[repo.FullName] = true
	}
	tracked := s.store.TrackedNames(ctx)
	for _, repo := range visible {
		if enabled[repo.FullName] || !repo.Permissions.Admin {
			continue
		}
		_, isTracked := tracked[repo.FullName]
		data.Other = append(data.Other, repoRow{
			FullName:      repo.FullName,
			DefaultBranch: repo.DefaultBranch,
			Tracked:       isTracked,
		})
	}

	s.render(w, "repos", data)
}

// handleRepo shows one repository: its scheduling state, the management
// actions, and its recent runs. It is the page that reaches a disabled
// repository, which no longer appears on the homepage.
func (s *Server) handleRepo(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.requireSession(w, r)
	if !ok {
		return
	}

	fullName := chi.URLParam(r, "owner") + "/" + chi.URLParam(r, "name")
	repo, tracked := s.store.GetTracked(r.Context(), fullName)
	if !tracked {
		writeError(w, http.StatusNotFound, "repository is not managed by this scheduler")
		return
	}

	data := repoPage{Login: sess.Login, CSRF: sess.CSRF, Repo: repo}
	data.Status = RepoStatus{Repo: repo.FullName, State: WorkerStateIdle}
	if statuses, err := s.repoStatuses(r.Context()); err != nil {
		logger.Error().Err(err).Msg("load repository state")
	} else if status, ok := statuses[repo.FullName]; ok {
		data.Status = status
	}

	runs, err := s.store.RunsForRepo(r.Context(), repo.FullName, 100)
	if err != nil {
		logger.Error().Err(err).Str("repo", repo.FullName).Msg("load runs")
	}
	data.Runs = runs

	s.render(w, "repo", data)
}

// logout drops the session and its cookie, then sends the browser to /login.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if sess := s.session(r); sess != nil {
		s.auth.sessions.Delete(r.Context(), sess.ID)
	}
	s.auth.clearSessionCookie(w)
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (s *Server) formSession(w http.ResponseWriter, r *http.Request) (*Session, bool) {
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid form")
		return nil, false
	}
	sess := s.session(r)
	if sess == nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return nil, false
	}
	if !checkCSRF(r, sess) {
		writeError(w, http.StatusForbidden, "invalid CSRF token")
		return nil, false
	}
	return sess, true
}

func (s *Server) handleEnable(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.formSession(w, r)
	if !ok {
		return
	}
	fullName := strings.TrimSpace(r.PostFormValue("repo"))
	if fullName == "" {
		writeError(w, http.StatusBadRequest, "missing repository")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	token, err := sess.accessToken(ctx, s.auth)
	if errors.Is(err, errSessionExpired) {
		s.logout(w, r)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	repos, err := s.forgejo.ListRepos(ctx, token)
	if err != nil {
		writeError(w, http.StatusBadGateway, "list repositories: "+err.Error())
		return
	}
	var target *ForgejoRepo
	for i := range repos {
		if repos[i].FullName == fullName {
			target = &repos[i]
			break
		}
	}
	if target == nil {
		writeError(w, http.StatusNotFound, "repository not found or not visible to your account")
		return
	}
	if !target.Permissions.Admin {
		writeError(w, http.StatusForbidden, "you need repository admin permission to install the webhook")
		return
	}

	hookToken := randomToken(24)
	if err := s.removeManagedHooks(ctx, token, fullName); err != nil {
		logger.Warn().Err(err).Str("repo", fullName).Msg("clean up old webhooks")
	}

	hook, err := s.forgejo.CreateHook(ctx, token, fullName, createHookOption{
		Type:   "forgejo",
		Active: true,
		Events: []string{"push", "pull_request", "pull_request_sync", "issue_comment", "issues"},
		Config: map[string]string{
			"url":          s.cfg.webhookURL(hookToken),
			"content_type": "json",
			"http_method":  "post",
			"secret":       hookToken,
		},
	})
	if err != nil {
		writeError(w, http.StatusBadGateway, "create webhook: "+err.Error())
		return
	}

	if err := s.store.Put(ctx, &TrackedRepo{
		FullName:      fullName,
		DefaultBranch: target.DefaultBranch,
		HookID:        hook.ID,
		HookToken:     hookToken,
		EnabledBy:     sess.Login,
		EnabledAt:     time.Now(),
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "save repository: "+err.Error())
		return
	}

	logger.Info().
		Str("repo", fullName).
		Str("by", sess.Login).
		Int64("hook", hook.ID).
		Msg("repository enabled")
	// Run once right away so onboarding PRs appear without waiting for an event.
	if err := s.sched.Enqueue(r.Context(), fullName, "enable", "", true); err != nil {
		logger.Error().Err(err).Str("repo", fullName).Msg("queue initial run")
	}
	redirectAfterForm(w, r, "/repos")
}

// redirectAfterForm returns to the page the form was submitted from, but only
// within this site.
func redirectAfterForm(w http.ResponseWriter, r *http.Request, fallback string) {
	target := r.PostFormValue("next")
	if !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || strings.ContainsAny(target, "\r\n") {
		target = fallback
	}
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) removeManagedHooks(ctx context.Context, token, fullName string) error {
	hooks, err := s.forgejo.ListHooks(ctx, token, fullName)
	if err != nil {
		return err
	}
	prefix := s.cfg.BaseURL + "/webhook/"
	for _, hook := range hooks {
		if !strings.HasPrefix(hook.URL, prefix) {
			continue
		}
		if err := s.forgejo.DeleteHook(ctx, token, fullName, hook.ID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) handleDisable(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.formSession(w, r)
	if !ok {
		return
	}
	fullName := strings.TrimSpace(r.PostFormValue("repo"))
	repo, tracked := s.store.Get(r.Context(), fullName)
	if !tracked {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	s.deleteHook(ctx, sess, repo)

	if err := s.store.ClearQueue(ctx, fullName); err != nil {
		logger.Warn().Err(err).Str("repo", fullName).Msg("clear pending run")
	}
	if err := s.store.Disable(ctx, fullName); err != nil {
		writeError(w, http.StatusInternalServerError, "disable repository: "+err.Error())
		return
	}
	logger.Info().Str("repo", fullName).Str("by", sess.Login).Msg("repository disabled")
	redirectAfterForm(w, r, "/")
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.formSession(w, r)
	if !ok {
		return
	}
	fullName := strings.TrimSpace(r.PostFormValue("repo"))
	repo, tracked := s.store.Get(r.Context(), fullName)
	if !tracked {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	s.deleteHook(ctx, sess, repo)

	if err := s.store.Delete(ctx, fullName); err != nil {
		writeError(w, http.StatusInternalServerError, "delete repository: "+err.Error())
		return
	}
	logger.Info().Str("repo", fullName).Str("by", sess.Login).Msg("repository deleted")
	http.Redirect(w, r, "/", http.StatusFound)
}

// deleteHook removes the webhook this service installed for repo.
func (s *Server) deleteHook(ctx context.Context, sess *Session, repo *TrackedRepo) {
	if token, err := sess.accessToken(ctx, s.auth); err == nil {
		if err := s.forgejo.DeleteHook(ctx, token, repo.FullName, repo.HookID); err != nil {
			logger.Warn().Err(err).Str("repo", repo.FullName).Int64("hook", repo.HookID).Msg("delete webhook")
		}
	} else {
		logger.Warn().Err(err).Str("repo", repo.FullName).Msg("cannot delete webhook, no valid token")
	}
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.formSession(w, r)
	if !ok {
		return
	}
	fullName := strings.TrimSpace(r.PostFormValue("repo"))
	if _, tracked := s.store.Get(r.Context(), fullName); !tracked {
		writeError(w, http.StatusNotFound, "repository is not enabled")
		return
	}
	if err := s.sched.Enqueue(r.Context(), fullName, "manual", "", true); err != nil {
		writeError(w, http.StatusInternalServerError, "queue run: "+err.Error())
		return
	}
	logger.Info().Str("repo", fullName).Str("by", sess.Login).Msg("manual run requested")
	redirectAfterForm(w, r, "/")
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	repoFilter := strings.TrimSpace(r.URL.Query().Get("repo"))

	var runs []RunRecord
	var err error
	if repoFilter == "" {
		runs, err = s.store.RecentRuns(r.Context(), 200)
	} else {
		runs, err = s.store.RunsForRepo(r.Context(), repoFilter, 200)
	}

	data := pageData{Login: sess.Login, CSRF: sess.CSRF, Runs: runs, RepoFilter: repoFilter}
	if err != nil {
		data.Error = "Could not read run history: " + err.Error()
	}
	s.render(w, "runs", data)
}

// runLogLines is how many trailing log lines the run detail page shows.
const runLogLines = 2000

func (s *Server) handleRunDetail(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	record, found := s.store.FindRun(r.Context(), id)
	if !found {
		writeError(w, http.StatusNotFound, "run not found")
		return
	}
	logText, err := s.store.ReadRunLog(r.Context(), id, runLogLines)
	if err != nil {
		logText = "could not read log: " + err.Error()
	}
	s.render(w, "run", pageData{Login: sess.Login, CSRF: sess.CSRF, Run: &record, Log: logText})
}

// handleRunLogDownload serves the log of a run as-is, so it can be saved and
// inspected elsewhere.
func (s *Server) handleRunLogDownload(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireSession(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "id")
	if _, found := s.store.FindRun(r.Context(), id); !found {
		writeError(w, http.StatusNotFound, "run not found")
		return
	}
	logBytes, err := s.store.RunLog(r.Context(), id)
	if err != nil {
		logger.Error().Err(err).Str("run", id).Msg("read run log")
		writeError(w, http.StatusInternalServerError, "could not read log")
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+id+`.log"`)
	w.Header().Set("Cache-Control", "no-store")
	// The body is program output: keep the browser from sniffing it into
	// something active if it is ever rendered inline.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	_, _ = w.Write(logBytes)
}

// runLogJSON feeds the polling loop of the run detail page. running=false tells
// the page to reload once and render the finished run.
type runLogJSON struct {
	Log     string `json:"log"`
	Running bool   `json:"running"`
}

func (s *Server) handleRunLogAPI(w http.ResponseWriter, r *http.Request) {
	if s.session(r) == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	id := chi.URLParam(r, "id")
	record, found := s.store.FindRun(r.Context(), id)
	if !found {
		http.Error(w, "run not found", http.StatusNotFound)
		return
	}
	logText, err := s.store.ReadRunLog(r.Context(), id, runLogLines)
	if err != nil {
		logger.Error().Err(err).Str("run", id).Msg("read run log")
		http.Error(w, "could not read log", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(runLogJSON{Log: logText, Running: record.Running})
}

type repoStatusJSON struct {
	State  WorkerState `json:"state"`
	Queued int         `json:"queued"`
}

func (s *Server) handleStatusAPI(w http.ResponseWriter, r *http.Request) {
	if s.session(r) == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	statuses, err := s.repoStatuses(r.Context())
	if err != nil {
		http.Error(w, "read queue state", http.StatusInternalServerError)
		return
	}
	out := make(map[string]repoStatusJSON)
	for _, repo := range s.store.List(r.Context()) {
		status := statuses[repo.FullName]
		if status.State == "" {
			status.State = WorkerStateIdle
		}
		out[repo.FullName] = repoStatusJSON{
			State:  status.State,
			Queued: status.Queued,
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	hookToken := chi.URLParam(r, "token")
	repo, ok := s.store.GetByToken(r.Context(), hookToken)
	if !ok {
		http.NotFound(w, r)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		http.Error(w, "cannot read body", http.StatusBadRequest)
		return
	}

	signature := r.Header.Get("X-Forgejo-Signature")
	if signature == "" {
		signature = r.Header.Get("X-Gitea-Signature")
	}
	if !verifySignature(hookToken, body, signature) {
		logger.Warn().Str("repo", repo.FullName).Msg("webhook signature mismatch")
		http.Error(w, "invalid signature", http.StatusForbidden)
		return
	}

	delivery := r.Header.Get("X-Forgejo-Delivery")
	if delivery == "" {
		delivery = r.Header.Get("X-Gitea-Delivery")
	}
	if s.dedupe.Seen(delivery) {
		logger.Info().Str("repo", repo.FullName).Str("delivery", delivery).Msg("duplicate webhook delivery ignored")
		_, _ = fmt.Fprint(w, `{"ok":true,"duplicate":true}`)
		return
	}

	var payload hookPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	if payload.Repository.FullName != "" && payload.Repository.FullName != repo.FullName {
		logger.Warn().
			Str("expected", repo.FullName).
			Str("payload", payload.Repository.FullName).
			Msg("webhook repository mismatch")
		http.Error(w, "repository mismatch", http.StatusBadRequest)
		return
	}

	event := r.Header.Get("X-Forgejo-Event")
	if event == "" {
		event = r.Header.Get("X-Gitea-Event")
	}

	decision := decideTrigger(event, &payload, s.botUser)
	if !decision.Trigger {
		logger.Debug().Str("repo", repo.FullName).Str("event", event).Str("reason", decision.Reason).Msg("webhook ignored")
		_, _ = fmt.Fprintf(w, `{"ok":true,"ignored":%q}`, decision.Reason)
		return
	}

	// Only a push to the default branch names a commit to report the run's
	// status on. Other triggers report on the default branch head instead.
	sha := ""
	if event == "push" {
		sha = payload.After
	}
	if err := s.sched.Enqueue(r.Context(), repo.FullName, event, sha, false); err != nil {
		logger.Error().Err(err).Str("repo", repo.FullName).Msg("queue webhook run")
		http.Error(w, "queue run", http.StatusInternalServerError)
		return
	}
	logger.Info().Str("repo", repo.FullName).Str("event", event).Str("reason", decision.Reason).Msg("webhook accepted")
	_, _ = fmt.Fprint(w, `{"ok":true}`)
}
