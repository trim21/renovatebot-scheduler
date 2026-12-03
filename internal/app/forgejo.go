package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
)

// ForgejoClient talks to the Forgejo REST API on behalf of an OAuth2 token or a PAT.
type ForgejoClient struct {
	client *resty.Client
}

func NewForgejoClient(baseURL string) *ForgejoClient {
	return &ForgejoClient{
		client: resty.New().
			SetBaseURL(strings.TrimRight(baseURL, "/")).
			SetTimeout(30*time.Second).
			SetHeader("Accept", "application/json"),
	}
}

type ForgejoUser struct {
	Login string `json:"login"`
}

// ForgejoRepo is the subset of the Forgejo repository schema this service reads.
type ForgejoRepo struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Permissions   struct {
		Admin bool `json:"admin"`
	} `json:"permissions"`
}

// ForgejoHook is the subset of the Forgejo webhook schema this service reads.
type ForgejoHook struct {
	ID  int64  `json:"id"`
	URL string `json:"url"`
}

// forgejoBranch is the subset of the Forgejo branch schema this service reads.
type forgejoBranch struct {
	Commit struct {
		ID string `json:"id"`
	} `json:"commit"`
}

// createCommitStatusOption holds the fields of a commit status this service sets.
type createCommitStatusOption struct {
	State       string `json:"state"`
	Context     string `json:"context,omitempty"`
	Description string `json:"description,omitempty"`
	TargetURL   string `json:"target_url,omitempty"`
}

type createHookOption struct {
	Type   string            `json:"type"`
	Active bool              `json:"active"`
	Events []string          `json:"events"`
	Config map[string]string `json:"config"`
}

// TokenSource returns a currently valid access token for the given session.
type TokenSource func(ctx context.Context) (string, error)

func (c *ForgejoClient) CurrentUser(ctx context.Context, token string) (string, error) {
	user, err := forgejoRequest[ForgejoUser](c, ctx, http.MethodGet, "/api/v1/user", token, nil, nil)
	if err != nil {
		return "", err
	}
	if user.Login == "" {
		return "", errors.New("forgejo returned an empty login")
	}
	return user.Login, nil
}

// ListRepos returns every repository the token owner can see, newest first.
func (c *ForgejoClient) ListRepos(ctx context.Context, token string) ([]ForgejoRepo, error) {
	const perPage = 50
	repos := make([]ForgejoRepo, 0, perPage)
	for page := 1; page <= 20; page++ {
		batch, err := forgejoRequest[[]ForgejoRepo](c, ctx, http.MethodGet, "/api/v1/user/repos", token, nil, url.Values{
			"page":  {strconv.Itoa(page)},
			"limit": {strconv.Itoa(perPage)},
			"sort":  {"updated"},
			"order": {"desc"},
		})
		if err != nil {
			return nil, err
		}
		repos = append(repos, batch...)
		if len(batch) < perPage {
			break
		}
	}
	return repos, nil
}

func (c *ForgejoClient) ListHooks(ctx context.Context, token, fullName string) ([]ForgejoHook, error) {
	return forgejoRequest[[]ForgejoHook](c, ctx, http.MethodGet, repoPath(fullName)+"/hooks", token, nil, nil)
}

func (c *ForgejoClient) CreateHook(ctx context.Context, token, fullName string, opt createHookOption) (*ForgejoHook, error) {
	hook, err := forgejoRequest[ForgejoHook](c, ctx, http.MethodPost, repoPath(fullName)+"/hooks", token, opt, nil)
	if err != nil {
		return nil, err
	}
	return &hook, nil
}

func (c *ForgejoClient) DeleteHook(ctx context.Context, token, fullName string, id int64) error {
	resp, err := c.request(ctx, token).Delete(repoPath(fullName) + "/hooks/" + strconv.FormatInt(id, 10))
	if err != nil {
		return fmt.Errorf("delete hook: %w", err)
	}
	if resp.StatusCode() == http.StatusNotFound {
		return nil
	}
	return checkResponse(resp)
}

// BranchHead returns the commit a branch currently points at.
func (c *ForgejoClient) BranchHead(ctx context.Context, token, fullName, branch string) (string, error) {
	b, err := forgejoRequest[forgejoBranch](c, ctx, http.MethodGet,
		repoPath(fullName)+"/branches/"+url.PathEscape(branch), token, nil, nil)
	if err != nil {
		return "", err
	}
	if b.Commit.ID == "" {
		return "", fmt.Errorf("branch %s of %s has no commit", branch, fullName)
	}
	return b.Commit.ID, nil
}

// CreateCommitStatus attaches a commit status to sha. Forgejo shows it as a
// check on the commit and the branch page.
func (c *ForgejoClient) CreateCommitStatus(ctx context.Context, token, fullName, sha string, opt createCommitStatusOption) error {
	_, err := forgejoRequest[struct{}](c, ctx, http.MethodPost,
		repoPath(fullName)+"/statuses/"+url.PathEscape(sha), token, opt, nil)
	return err
}

func repoPath(fullName string) string {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok {
		return "/api/v1/repos/" + url.PathEscape(fullName)
	}
	return "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name)
}

// forgejoRequest sends a request to the Forgejo API and decodes its JSON
// response into T. A nil body sends no request body.
func forgejoRequest[T any](c *ForgejoClient, ctx context.Context, method, path, token string, body any, query url.Values) (T, error) {
	var out T
	req := c.request(ctx, token).SetResult(&out)
	if body != nil {
		req.SetBody(body)
	}
	if len(query) > 0 {
		req.SetQueryParamsFromValues(query)
	}
	resp, err := req.Execute(method, path)
	if err != nil {
		return out, fmt.Errorf("%s %s: %w", method, path, err)
	}
	if err := checkResponse(resp); err != nil {
		var zero T
		return zero, err
	}
	return out, nil
}

// request builds a request with the client-wide headers and, for a PAT, the
// Forgejo "token" authorization scheme.
func (c *ForgejoClient) request(ctx context.Context, token string) *resty.Request {
	req := c.client.R().SetContext(ctx).ForceContentType("application/json")
	if token != "" {
		req.SetAuthScheme("token").SetAuthToken(token)
	}
	return req
}

// checkResponse turns a non-2xx response into an error carrying a truncated
// body, which is where Forgejo puts its error messages.
func checkResponse(resp *resty.Response) error {
	if resp.StatusCode() < 300 {
		return nil
	}
	body := resp.String()
	if len(body) > 2048 {
		body = body[:2048]
	}
	return fmt.Errorf("%s %s: %s: %s", resp.Request.Method, resp.Request.URL, resp.Status(), strings.TrimSpace(body))
}
