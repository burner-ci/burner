// Package github is the forge github.com.
package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/token"
)

// API is GitHub's REST API root.
const API = "https://api.github.com"

// Client asks GitHub's REST API. The token is asked for on every call, so no
// copy of it is kept.
type Client struct {
	Base  string // API, or a test server
	HTTP  *http.Client
	Token func(ctx context.Context) (string, error)
}

// DefaultToken is burner's token (section 2): the one set with burner token
// set, else gh's.
func DefaultToken(ctx context.Context) (string, error) {
	dir, err := config.DefaultDir()
	if err != nil {
		return "", err
	}
	tok, from, err := token.Default(dir).Get(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNoToken, err)
	}
	tokenFrom.Store(from)
	return tok, nil
}

var tokenFrom atomic.Value

// TokenFrom is where the token burner used last came from (token.FromGH,
// FromKeychain, FromFile), or "" before any.
func TokenFrom() string {
	s, _ := tokenFrom.Load().(string)
	return s
}

// ExpiryHeader is where GitHub says when the token of a request expires: a
// fine-grained or a classic token with an end date has it on every answer
// ("2026-12-06 05:00:00 UTC"); a token without one, gh's sign-in among them,
// doesn't.
const ExpiryHeader = "GitHub-Authentication-Token-Expiration"

// expiry is GitHub's word on one token: which (a fingerprint, never the
// token), and when it ends.
type expiry struct {
	token string
	at    time.Time
	known bool
}

var (
	tokenExpiry atomic.Value // expiry
	tokenUsed   atomic.Value // the fingerprint of the token burner used last
)

// fingerprint names a token without being one.
func fingerprint(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:8])
}

// TokenExpires is when the token burner used last expires, as GitHub said
// with its answer to that token; ok is false when GitHub gave no date (a
// token that doesn't expire), hasn't answered that token yet, or its word was
// of another token (the one before, replaced since).
func TokenExpires() (at time.Time, ok bool) {
	e, _ := tokenExpiry.Load().(expiry)
	used, _ := tokenUsed.Load().(string)
	if !e.known || e.token != used {
		return time.Time{}, false
	}
	return e.at, true
}

// noteExpiry keeps what an answer GitHub gave to a token says of its end. A
// date burner can't read is no date. Only the token used last is noted: a
// late answer to the one it replaced says nothing of it.
func noteExpiry(h http.Header, tok string) {
	fp := fingerprint(tok)
	if used, _ := tokenUsed.Load().(string); used != fp {
		return
	}
	v := strings.TrimSpace(h.Get(ExpiryHeader))
	// A zone by name is UTC only: Go reads any other name as no offset at
	// all, which would be hours off.
	for _, layout := range []string{"2006-01-02 15:04:05 UTC", "2006-01-02 15:04:05 -0700", time.RFC3339} {
		if at, err := time.Parse(layout, v); err == nil {
			tokenExpiry.Store(expiry{token: fp, at: at.UTC(), known: true})
			return
		}
	}
	tokenExpiry.Store(expiry{token: fp})
}

// ErrNoToken is burner's token not to be had at all: none kept and gh not
// signed in, or the one kept unreadable.
var ErrNoToken = errors.New("burner has no token it can use")

// New is a Client for github.com with burner's token.
func New() *Client {
	return &Client{Base: API, HTTP: &http.Client{Timeout: 30 * time.Second}, Token: DefaultToken}
}

// ErrOtherHost is a redirect away from the API's host. The token goes to that
// host only, whatever the HTTP client would do: such a redirect is refused.
var ErrOtherHost = errors.New("GitHub redirected to another host, and burner's token goes to its API host only")

// client is c.HTTP with burner's redirect rule: a redirect is followed only to
// the API's own scheme, host and port, so the token is never sent elsewhere.
func (c *Client) client() *http.Client {
	hc := http.Client{}
	if c.HTTP != nil {
		hc = *c.HTTP
	}
	base, _ := url.Parse(c.Base)
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Go would follow a redirected DELETE as a GET, and its 200 would read
		// as the removal done: only reads follow a redirect.
		if m := via[0].Method; m != http.MethodGet && m != http.MethodHead {
			return fmt.Errorf("GitHub redirected a %s; burner doesn't follow it", m)
		}
		if base == nil || req.URL.Scheme != base.Scheme || req.URL.Host != base.Host {
			return fmt.Errorf("%w (%s)", ErrOtherHost, req.URL.Host)
		}
		if len(via) >= 5 {
			return errors.New("GitHub redirected too many times")
		}
		return nil
	}
	return &hc
}

// ErrRateLimited is GitHub refusing calls until its limit resets.
var ErrRateLimited = errors.New("GitHub's rate limit for this token is used up")

// ErrToken is a token GitHub doesn't accept.
var ErrToken = errors.New("GitHub doesn't accept the token")

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub answered %d: %s", e.Status, e.Message)
}

const maxBody = 1 << 20

// errNotFound is a 404. Only the repository's own lookup turns it into
// forge.ErrNoRepo: a 404 on one of its settings says nothing of the repo's
// existence.
var errNotFound = errors.New("GitHub answered 404")

// get fetches path into v. A 404 is errNotFound. Whatever comes back is
// checked to be JSON of the expected shape by the caller: an error page can
// look like an answer.
func (c *Client) get(ctx context.Context, path string, v any) error {
	return c.request(ctx, http.MethodGet, path, v)
}

// request is one call to the API. v is nil for a call that answers nothing
// (204).
func (c *Client) request(ctx context.Context, method, path string, v any) error {
	tok, err := c.Token(ctx)
	if err != nil {
		return err
	}
	tokenUsed.Store(fingerprint(tok))
	// The token goes to the API's own scheme and host, whatever path is
	// asked: a path is an absolute one, and what it makes is checked.
	base, err := url.Parse(c.Base)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return fmt.Errorf("%q is not a path of GitHub's API", path)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.Base, "/")+path, nil)
	if err != nil {
		return err
	}
	if req.URL.Scheme != base.Scheme || req.URL.Host != base.Host || req.URL.User != nil {
		return fmt.Errorf("%w (%s)", ErrOtherHost, req.URL.Host)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", "burner")
	resp, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("asking GitHub: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("reading GitHub's answer: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		noteExpiry(resp.Header, tok) // the token was taken: what GitHub says of its end
	}
	switch {
	case resp.StatusCode == http.StatusOK:
	case resp.StatusCode == http.StatusNoContent && v == nil:
		return nil
	case resp.StatusCode == http.StatusNotFound:
		return errNotFound
	case resp.StatusCode == http.StatusUnauthorized:
		return ErrToken
	case (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) &&
		(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""):
		return fmt.Errorf("%w (until %s)", ErrRateLimited, resetTime(resp.Header))
	default:
		var m struct {
			Message string `json:"message"`
		}
		json.Unmarshal(body, &m)
		if m.Message == "" {
			m.Message = http.StatusText(resp.StatusCode)
		}
		return &apiError{Status: resp.StatusCode, Message: m.Message}
	}
	if v == nil {
		return nil
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		return fmt.Errorf("GitHub's answer to %s is not JSON (%q)", path, ct)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("GitHub's answer to %s doesn't parse: %w", path, err)
	}
	return nil
}

func resetTime(h http.Header) string {
	if s, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		return time.Unix(s, 0).UTC().Format(time.RFC3339)
	}
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil {
		return fmt.Sprintf("%d seconds from now", s)
	}
	return "later"
}

// Get fetches an API path into v, under the client's token and redirect rules.
// A 404 is errors.Is(err, ErrNotFound).
// path is an absolute path of the API: one that would make another host
// (".evil.example/x", "@evil.example/x") is refused before the token goes.
func (c *Client) Get(ctx context.Context, path string, v any) error {
	base, err := url.Parse(c.Base)
	if err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimSuffix(c.Base, "/") + path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") ||
		u.Scheme != base.Scheme || u.Host != base.Host || u.User != nil {
		return fmt.Errorf("%q is not a path of GitHub's API", path)
	}
	err = c.get(ctx, path, v)
	if errors.Is(err, errNotFound) {
		return fmt.Errorf("%s: %w", path, ErrNotFound)
	}
	return err
}

// ErrNotFound is a path GitHub answers 404 for.
var ErrNotFound = errors.New("GitHub has nothing there")

// The values of a public repo's fork pull request approval setting.
const (
	ApprovalNewToGitHub = "first_time_contributors_new_to_github"
	ApprovalFirstTime   = "first_time_contributors"
	ApprovalAllOutside  = "all_external_contributors"
)

// Check asks GitHub what burner needs to know of a repository.
func (c *Client) Check(ctx context.Context, r forge.Repo) (forge.RepoInfo, error) {
	base := "/repos/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Name)
	var repo struct {
		ID          *int64  `json:"id"`
		FullName    *string `json:"full_name"`
		Private     *bool   `json:"private"`
		Visibility  string  `json:"visibility"`
		Archived    bool    `json:"archived"`
		Permissions *struct {
			Admin *bool `json:"admin"`
		} `json:"permissions"`
	}
	if err := c.get(ctx, base, &repo); errors.Is(err, errNotFound) {
		return forge.RepoInfo{}, fmt.Errorf("%s: %w", r, forge.ErrNoRepo)
	} else if err != nil {
		return forge.RepoInfo{}, fmt.Errorf("%s: %w", r, err)
	}
	if repo.ID == nil || repo.FullName == nil || repo.Private == nil || repo.Permissions == nil || repo.Permissions.Admin == nil {
		return forge.RepoInfo{}, fmt.Errorf("%s: GitHub's answer lacks the repo's ID, name, visibility or permissions", r)
	}
	if *repo.ID <= 0 {
		return forge.RepoInfo{}, fmt.Errorf("%s: GitHub gave it the ID %d", r, *repo.ID)
	}
	name, err := forge.ParseRepo(*repo.FullName)
	if err != nil {
		return forge.RepoInfo{}, fmt.Errorf("%s: GitHub named it oddly: %w", r, err)
	}
	info := forge.RepoInfo{ID: *repo.ID, Repo: name, Admin: *repo.Permissions.Admin, Archived: repo.Archived}
	switch {
	case repo.Visibility == forge.Private || repo.Visibility == forge.Public || repo.Visibility == forge.Internal:
		info.Visibility = repo.Visibility
	case repo.Visibility == "" && *repo.Private:
		info.Visibility = forge.Private
	case repo.Visibility == "" && !*repo.Private:
		info.Visibility = forge.Public
	default:
		return forge.RepoInfo{}, fmt.Errorf("%s: unknown visibility %q", r, repo.Visibility)
	}
	// An internal repository is reported as private too: only private and public
	// must agree with the flag.
	if (info.Visibility == forge.Private && !*repo.Private) || (info.Visibility == forge.Public && *repo.Private) {
		return forge.RepoInfo{}, fmt.Errorf("%s: GitHub's answer contradicts itself on visibility", r)
	}
	if !info.Admin {
		return info, nil // the rest needs admin; the policy refuses anyway
	}
	// The settings of this repo, by its ID: by name, a rename and another repo
	// taking the name in between would give that repo's settings.
	base = fmt.Sprintf("/repositories/%d", info.ID)
	var actions struct {
		Enabled *bool `json:"enabled"`
	}
	if err := c.get(ctx, base+"/actions/permissions", &actions); err != nil {
		return forge.RepoInfo{}, fmt.Errorf("%s: its Actions settings: %w", r, err)
	}
	if actions.Enabled == nil {
		return forge.RepoInfo{}, fmt.Errorf("%s: GitHub's answer on Actions lacks whether they are enabled", r)
	}
	info.ActionsEnabled = *actions.Enabled
	if info.Visibility == forge.Public {
		// Only a public repo has this setting: a private one gets 422.
		var appr struct {
			Policy *string `json:"approval_policy"`
		}
		if err := c.get(ctx, base+"/actions/permissions/fork-pr-contributor-approval", &appr); err != nil {
			return forge.RepoInfo{}, fmt.Errorf("%s: its approval setting for outside contributors: %w", r, err)
		}
		switch p := ptr(appr.Policy); p {
		case ApprovalNewToGitHub, ApprovalFirstTime, ApprovalAllOutside:
			info.ApprovalSetting = p
			info.ApprovalForAllOutside = p == ApprovalAllOutside
		default:
			return forge.RepoInfo{}, fmt.Errorf("%s: unknown approval setting %q", r, p)
		}
	}
	return info, nil
}

func ptr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// RepoByID is the repository GitHub gives that ID now, by its current name:
// a repository renamed is found, and a name given since to another
// repository isn't mistaken for it. forge.ErrNoRepo when GitHub has none this
// credential can see.
func (c *Client) RepoByID(ctx context.Context, id int64) (forge.Repo, error) {
	if id <= 0 {
		return forge.Repo{}, fmt.Errorf("no repository has the ID %d", id)
	}
	var repo struct {
		ID       *int64  `json:"id"`
		FullName *string `json:"full_name"`
	}
	if err := c.get(ctx, "/repositories/"+strconv.FormatInt(id, 10), &repo); errors.Is(err, errNotFound) {
		return forge.Repo{}, fmt.Errorf("repository %d: %w", id, forge.ErrNoRepo)
	} else if err != nil {
		return forge.Repo{}, fmt.Errorf("repository %d: %w", id, err)
	}
	if repo.ID == nil || *repo.ID != id || repo.FullName == nil {
		return forge.Repo{}, fmt.Errorf("repository %d: GitHub's answer isn't that repository's", id)
	}
	return forge.ParseRepo(*repo.FullName)
}
