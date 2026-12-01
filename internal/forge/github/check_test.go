package github

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/burner-ci/burner/internal/forge"
	"time"
)

// fakeGitHub answers the three calls of Check from a table, path to answer.
type fakeGitHub struct {
	mu      sync.Mutex
	answers map[string]answer
	seen    []string
	auth    []string
}

type answer struct {
	status int
	body   string
	header map[string]string
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.seen = append(f.seen, r.URL.Path)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	a, ok := f.answers[r.URL.Path]
	f.mu.Unlock()
	if !ok {
		a = answer{status: 404, body: `{"message":"Not Found"}`}
	}
	if a.header["Content-Type"] == "" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
	for k, v := range a.header {
		w.Header().Set(k, v)
	}
	w.WriteHeader(a.status)
	w.Write([]byte(a.body))
}

// repoJSON is GitHub's answer for a repo, in the shape seen on 2026-11-29 (the
// fields burner reads, and a few it doesn't).
func repoJSON(fullName, visibility string, admin bool) string {
	b, _ := json.Marshal(map[string]any{"id": 1476798691, "full_name": fullName, "private": visibility != "public",
		"visibility": visibility, "archived": false, "default_branch": "main",
		"permissions": map[string]bool{"admin": admin, "maintain": admin, "pull": true, "push": true, "triage": true}})
	return string(b)
}

// The real answers, seen on 2026-11-29: Actions settings of a repo, and the
// approval setting of a new public repo (its default). All three values were
// set and read back on a real public repo that day: they are as documented,
// and GitHub refuses any other ("Must be one of the following: ...").
const (
	actionsJSON  = `{"allowed_actions":"all","enabled":true,"sha_pinning_required":false}`
	approvalJSON = `{"approval_policy":"first_time_contributors"}`
)

const base = "/repos/octo/demo"

// byID is where the repo's settings are asked, once its ID is known: by name,
// a rename in between would give another repo's settings.
const byID = "/repositories/1476798691"

func setup(t *testing.T, answers map[string]answer) (*Client, *fakeGitHub) {
	t.Helper()
	f := &fakeGitHub{answers: answers}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return &Client{Base: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) {
		return "tok_0123456789abcdefghij", nil
	}}, f
}

var demo = forge.Repo{Owner: "octo", Name: "demo"}

func ok(body string) answer { return answer{status: 200, body: body} }

func TestCheckPrivate(t *testing.T) {
	c, f := setup(t, map[string]answer{
		base:                          ok(repoJSON("Octo/Demo", "private", true)),
		byID + "/actions/permissions": ok(actionsJSON),
	})
	info, err := c.Check(context.Background(), demo)
	if err != nil {
		t.Fatal(err)
	}
	want := forge.RepoInfo{ID: 1476798691, Repo: forge.Repo{Owner: "Octo", Name: "Demo"}, Visibility: forge.Private, Admin: true, ActionsEnabled: true}
	if info != want {
		t.Fatalf("%+v", info)
	}
	for _, p := range f.seen {
		if strings.Contains(p, "fork-pr") {
			t.Fatal("asked a private repo for a setting only public ones have")
		}
	}
	if f.auth[0] != "Bearer tok_0123456789abcdefghij" {
		t.Fatalf("auth header %q", f.auth[0])
	}
}

// A new public repo, as GitHub really answered for one: refused by default.
func TestCheckPublicAsSeen(t *testing.T) {
	c, _ := setup(t, map[string]answer{
		base:                          ok(repoJSON("octo/demo", "public", true)),
		byID + "/actions/permissions": ok(actionsJSON),
		byID + "/actions/permissions/fork-pr-contributor-approval": ok(approvalJSON),
	})
	info, err := c.Check(context.Background(), demo)
	if err != nil || info.ApprovalSetting != ApprovalFirstTime || info.ApprovalForAllOutside {
		t.Fatalf("%+v %v", info, err)
	}
}

// GitHub reports an internal repo as private too.
func TestCheckInternal(t *testing.T) {
	c, _ := setup(t, map[string]answer{
		base:                                  ok(`{"id":7,"full_name":"octo/demo","private":true,"visibility":"internal","permissions":{"admin":true}}`),
		"/repositories/7/actions/permissions": ok(actionsJSON),
	})
	info, err := c.Check(context.Background(), demo)
	if err != nil || info.Visibility != forge.Internal {
		t.Fatalf("%+v %v", info, err)
	}
}

// The token goes to the API's host only: a redirect elsewhere is refused before
// anything reaches the other host.
func TestTokenNeverLeavesTheHost(t *testing.T) {
	other := &fakeGitHub{answers: map[string]answer{base: ok(repoJSON("octo/demo", "private", true))}}
	otherSrv := httptest.NewServer(other)
	defer otherSrv.Close()
	for _, status := range []int{301, 302, 307, 308} {
		redirector := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, otherSrv.URL+r.URL.Path, status)
		})
		srv := httptest.NewServer(redirector)
		c := &Client{Base: srv.URL, HTTP: &http.Client{}, Token: func(context.Context) (string, error) {
			return "tok_0123456789abcdefghij", nil
		}}
		_, err := c.Check(context.Background(), demo)
		srv.Close()
		if !errors.Is(err, ErrOtherHost) {
			t.Errorf("%d: %v", status, err)
		}
	}
	if len(other.seen) != 0 {
		t.Fatalf("the other host was asked %d times (auth %q)", len(other.seen), other.auth)
	}
	// The same host may redirect (a renamed repo): followed, with the token.
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/octo/old", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srvURL+"/repositories/7", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/repositories/7", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(repoJSON("octo/new", "private", false)))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL
	c := &Client{Base: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { return "tok_0123456789abcdefghij", nil }}
	info, err := c.Check(context.Background(), forge.Repo{Owner: "octo", Name: "old"})
	if err != nil || info.Repo.Name != "new" {
		t.Fatalf("same-host redirect: %+v %v", info, err)
	}
}

func TestCheckPublicApproval(t *testing.T) {
	for policy, all := range map[string]bool{
		ApprovalAllOutside: true, ApprovalFirstTime: false, ApprovalNewToGitHub: false,
	} {
		c, _ := setup(t, map[string]answer{
			base:                          ok(repoJSON("octo/demo", "public", true)),
			byID + "/actions/permissions": ok(`{"enabled":true}`),
			byID + "/actions/permissions/fork-pr-contributor-approval": ok(`{"approval_policy":"` + policy + `"}`),
		})
		info, err := c.Check(context.Background(), demo)
		if err != nil || info.Visibility != forge.Public || info.ApprovalForAllOutside != all || info.ApprovalSetting != policy {
			t.Errorf("%s: %+v %v", policy, info, err)
		}
	}
}

func TestCheckNotAdminAsksNoMore(t *testing.T) {
	c, f := setup(t, map[string]answer{base: ok(repoJSON("octo/demo", "public", false))})
	info, err := c.Check(context.Background(), demo)
	if err != nil || info.Admin || len(f.seen) != 1 {
		t.Fatalf("%+v %v %v", info, err, f.seen)
	}
}

func TestCheckErrors(t *testing.T) {
	cases := map[string]struct {
		answers map[string]answer
		want    error  // errors.Is, or nil to match text
		text    string // part of the error
	}{
		"missing":   {map[string]answer{}, forge.ErrNoRepo, ""},
		"bad token": {map[string]answer{base: {status: 401, body: `{"message":"Bad credentials"}`}}, ErrToken, ""},
		"rate limited": {map[string]answer{base: {status: 403, body: `{"message":"API rate limit exceeded"}`,
			header: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1800000000"}}}, ErrRateLimited, ""},
		"secondary limit": {map[string]answer{base: {status: 429, body: `{}`,
			header: map[string]string{"Retry-After": "60"}}}, ErrRateLimited, ""},
		"server error": {map[string]answer{base: {status: 502, body: `<html>bad gateway</html>`,
			header: map[string]string{"Content-Type": "text/html"}}}, nil, "502"},
		"html page with 200": {map[string]answer{base: {status: 200, body: `<html>login</html>`,
			header: map[string]string{"Content-Type": "text/html"}}}, nil, "not JSON"},
		"no permissions": {map[string]answer{base: ok(`{"id":7,"full_name":"octo/demo","private":true}`)}, nil, "lacks"},
		"no id":          {map[string]answer{base: ok(`{"full_name":"octo/demo","private":true,"permissions":{"admin":true}}`)}, nil, "lacks"},
		"zero id":        {map[string]answer{base: ok(`{"id":0,"full_name":"octo/demo","private":true,"permissions":{"admin":true}}`)}, nil, "ID 0"},
		"odd name":       {map[string]answer{base: ok(repoJSON("octo/demo/x", "private", true))}, nil, "oddly"},
		"odd visibility": {map[string]answer{base: ok(`{"id":7,"full_name":"octo/demo","private":true,"visibility":"secret","permissions":{"admin":true}}`)}, nil, "unknown visibility"},
		"contradiction":  {map[string]answer{base: ok(`{"id":7,"full_name":"octo/demo","private":false,"visibility":"private","permissions":{"admin":true}}`)}, nil, "contradicts"},
		"actions shape": {map[string]answer{base: ok(repoJSON("octo/demo", "private", true)),
			byID + "/actions/permissions": ok(`{}`)}, nil, "enabled"},
		"approval unknown": {map[string]answer{base: ok(repoJSON("octo/demo", "public", true)),
			byID + "/actions/permissions":                              ok(`{"enabled":true}`),
			byID + "/actions/permissions/fork-pr-contributor-approval": ok(`{"approval_policy":"everyone"}`)}, nil, "unknown approval"},
		"not json": {map[string]answer{base: ok(`{"full_name":`)}, nil, "doesn't parse"},
	}
	for name, c := range cases {
		cl, _ := setup(t, c.answers)
		_, err := cl.Check(context.Background(), demo)
		switch {
		case err == nil:
			t.Errorf("%s: no error", name)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: %v", name, err)
		case c.text != "" && !strings.Contains(err.Error(), c.text):
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Another scheme on the same host and port is another host for the token: the
// redirect is refused before any request is made over it. (A plain request to
// the TLS port couldn't be seen anyway: the error is what proves it.)
func TestTokenNotSentOverAnotherScheme(t *testing.T) {
	var tlsURL string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+strings.TrimPrefix(tlsURL, "https://")+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	tlsURL = srv.URL
	c := &Client{Base: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { return "tok_0123456789abcdefghij", nil }}
	if _, err := c.Check(context.Background(), demo); !errors.Is(err, ErrOtherHost) {
		t.Fatalf("https to http: %v", err)
	}
}

// A 404 on a setting is not "no such repository": remove would otherwise take
// the entry listed under the name.
func TestSettings404IsNotNoRepo(t *testing.T) {
	for _, answers := range []map[string]answer{
		{base: ok(repoJSON("octo/demo", "private", true))},                                                // Actions settings 404
		{base: ok(repoJSON("octo/demo", "public", true)), byID + "/actions/permissions": ok(actionsJSON)}, // approval 404
	} {
		c, _ := setup(t, answers)
		_, err := c.Check(context.Background(), demo)
		if err == nil || errors.Is(err, forge.ErrNoRepo) {
			t.Fatalf("a setting's 404 read as a missing repo: %v", err)
		}
	}
}

// GitHub says when a token ends, on every answer to it: kept from an answer
// that took the token, and from no other.
func TestTokenExpiryRead(t *testing.T) {
	header, status := "2026-12-06 05:00:00 UTC", http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if header != "" {
			w.Header().Set(ExpiryHeader, header)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { return "t", nil }}
	var v struct{}
	if err := c.Get(context.Background(), "/rate_limit", &v); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 6, 5, 0, 0, 0, time.UTC)
	if at, ok := TokenExpires(); !ok || !at.Equal(want) {
		t.Fatalf("%v %v", at, ok)
	}
	// An answer that refuses the token says nothing of it: the last word stands.
	header, status = "", http.StatusUnauthorized
	if err := c.Get(context.Background(), "/rate_limit", &v); !errors.Is(err, ErrToken) {
		t.Fatalf("got %v", err)
	}
	if at, ok := TokenExpires(); !ok || !at.Equal(want) {
		t.Fatalf("a refused answer changed it: %v %v", at, ok)
	}
	// The same day, written with an offset.
	header, status = "2026-12-06 07:00:00 +0200", http.StatusOK
	c.Get(context.Background(), "/rate_limit", &v)
	if at, ok := TokenExpires(); !ok || !at.Equal(want) {
		t.Fatalf("%v %v", at, ok)
	}
	// A token with no end (gh's): no date, and none kept from the one before.
	header = ""
	c.Get(context.Background(), "/rate_limit", &v)
	if _, ok := TokenExpires(); ok {
		t.Fatal("a date for a token GitHub gave none for")
	}
	// Another zone by name isn't read as UTC: no date.
	header = "2026-12-06 05:00:00 PST"
	c.Get(context.Background(), "/rate_limit", &v)
	if at, ok := TokenExpires(); ok {
		t.Fatalf("a date in PST read as %v", at)
	}
	// A date burner can't read is no date.
	header = "next Tuesday"
	c.Get(context.Background(), "/rate_limit", &v)
	if _, ok := TokenExpires(); ok {
		t.Fatal("a date read from words that aren't one")
	}
}

// The expiry is of one token: a token that replaced it, refused or not yet
// answered, has none of the one before; and a late answer to the one before
// says nothing of the new one.
func TestTokenExpiryIsOfOneToken(t *testing.T) {
	header := "2026-12-06 05:00:00 UTC"
	status := http.StatusOK
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h, st := header, status
		mu.Unlock()
		if h != "" {
			w.Header().Set(ExpiryHeader, h)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	tok := "token-a"
	c := &Client{Base: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { mu.Lock(); defer mu.Unlock(); return tok, nil }}
	var v struct{}
	c.Get(context.Background(), "/rate_limit", &v)
	if _, ok := TokenExpires(); !ok {
		t.Fatal("no date for token A")
	}
	// Replaced by B, which GitHub refuses: nothing of A's date stays.
	mu.Lock()
	tok, status = "token-b", http.StatusUnauthorized
	mu.Unlock()
	c.Get(context.Background(), "/rate_limit", &v)
	if at, ok := TokenExpires(); ok {
		t.Fatalf("token A's date %v kept for token B", at)
	}
	// A late answer to A, after B is in use: it says nothing of B.
	noteExpiry(http.Header{ExpiryHeader: []string{"2026-12-02 05:00:00 UTC"}}, "token-a")
	if at, ok := TokenExpires(); ok {
		t.Fatalf("a late answer to token A gave B the date %v", at)
	}
	// B taken: its own date.
	mu.Lock()
	status, header = http.StatusOK, "2027-03-01 00:00:00 UTC"
	mu.Unlock()
	c.Get(context.Background(), "/rate_limit", &v)
	if at, ok := TokenExpires(); !ok || at.Year() != 2027 {
		t.Fatalf("%v %v", at, ok)
	}
}

// A repository by its ID: its name now, or ErrNoRepo; an answer for another ID
// is refused.
func TestRepoByID(t *testing.T) {
	c, _ := setup(t, map[string]answer{
		byID:              ok(repoJSON("Octo/Renamed", "private", true)),
		"/repositories/7": {status: 404, body: `{"message":"Not Found"}`},
		"/repositories/8": ok(repoJSON("octo/other", "private", true)),
	})
	r, err := c.RepoByID(context.Background(), 1476798691)
	if err != nil || r != (forge.Repo{Owner: "Octo", Name: "Renamed"}) {
		t.Fatal(r, err)
	}
	if _, err := c.RepoByID(context.Background(), 7); !errors.Is(err, forge.ErrNoRepo) {
		t.Fatal(err)
	}
	if _, err := c.RepoByID(context.Background(), 8); err == nil {
		t.Fatal("took another repository's answer")
	}
}
