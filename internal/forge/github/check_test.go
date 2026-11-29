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

func repoJSON(fullName, visibility string, admin bool) string {
	b, _ := json.Marshal(map[string]any{"full_name": fullName, "private": visibility != "public",
		"visibility": visibility, "archived": false, "permissions": map[string]bool{"admin": admin, "push": true}})
	return string(b)
}

const base = "/repos/octo/demo"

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
		base + "/actions/permissions": ok(`{"enabled":true,"allowed_actions":"all"}`),
	})
	info, err := c.Check(context.Background(), demo)
	if err != nil {
		t.Fatal(err)
	}
	want := forge.RepoInfo{Repo: forge.Repo{Owner: "Octo", Name: "Demo"}, Visibility: forge.Private, Admin: true, ActionsEnabled: true}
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

func TestCheckPublicApproval(t *testing.T) {
	for policy, all := range map[string]bool{
		ApprovalAllOutside: true, ApprovalFirstTime: false, ApprovalNewToGitHub: false,
	} {
		c, _ := setup(t, map[string]answer{
			base:                          ok(repoJSON("octo/demo", "public", true)),
			base + "/actions/permissions": ok(`{"enabled":true}`),
			base + "/actions/permissions/fork-pr-contributor-approval": ok(`{"approval_policy":"` + policy + `"}`),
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
		"no permissions": {map[string]answer{base: ok(`{"full_name":"octo/demo","private":true}`)}, nil, "lacks"},
		"odd name":       {map[string]answer{base: ok(repoJSON("octo/demo/x", "private", true))}, nil, "oddly"},
		"odd visibility": {map[string]answer{base: ok(`{"full_name":"octo/demo","private":true,"visibility":"secret","permissions":{"admin":true}}`)}, nil, "unknown visibility"},
		"contradiction":  {map[string]answer{base: ok(`{"full_name":"octo/demo","private":false,"visibility":"private","permissions":{"admin":true}}`)}, nil, "contradicts"},
		"actions shape": {map[string]answer{base: ok(repoJSON("octo/demo", "private", true)),
			base + "/actions/permissions": ok(`{}`)}, nil, "enabled"},
		"approval unknown": {map[string]answer{base: ok(repoJSON("octo/demo", "public", true)),
			base + "/actions/permissions":                              ok(`{"enabled":true}`),
			base + "/actions/permissions/fork-pr-contributor-approval": ok(`{"approval_policy":"everyone"}`)}, nil, "unknown approval"},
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

func TestGHEnv(t *testing.T) {
	got := ghEnv([]string{"PATH=/bin", "HOME=/h", "AWS_SECRET=x", "GH_CONFIG_DIR=/c", "BURNER_TOKEN=y", "SSH_AUTH_SOCK=/s"})
	if strings.Join(got, " ") != "PATH=/bin HOME=/h GH_CONFIG_DIR=/c" {
		t.Fatal(got)
	}
}
