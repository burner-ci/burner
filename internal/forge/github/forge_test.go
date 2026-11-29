package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/ledger"
)

const pat = "tok_0123456789abcdefghij"

type recorder struct {
	mu   sync.Mutex
	reqs []string
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req.URL.Host)
	r.mu.Unlock()
	return &http.Response{StatusCode: 200, Body: http.NoBody, Header: http.Header{}, Request: req}, nil
}

func TestTokenGuard(t *testing.T) {
	api, _ := url.Parse("https://api.github.com")
	rec := &recorder{}
	g := tokenGuard{base: rec, token: pat, api: api}
	do := func(u, auth string) error {
		req, _ := http.NewRequest("GET", u, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		_, err := g.RoundTrip(req)
		return err
	}
	if err := do("https://api.github.com/repos/o/r", "Bearer "+pat); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"https://broker.actions.githubusercontent.com/x", "http://api.github.com/x", "https://api.github.com:8443/x"} {
		if err := do(u, "Bearer "+pat); !errors.Is(err, ErrOtherHost) {
			t.Errorf("%s with the token: %v", u, err)
		}
	}
	if err := do("https://evil.example/x?t="+pat, ""); !errors.Is(err, ErrOtherHost) {
		t.Error("the token in a URL to another host")
	}
	if err := do("https://broker.actions.githubusercontent.com/x", "Bearer some-other-token"); err != nil {
		t.Errorf("another credential to another host: %v", err)
	}
	if len(rec.reqs) != 2 {
		t.Fatalf("what went out: %v", rec.reqs)
	}
}

// fakeJWT is a token with an expiry, as the actions service's admin token is.
func fakeJWT() string {
	enc := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{"exp": time.Now().Add(time.Hour).Unix()})
	return enc([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + enc(claims) + ".sig"
}

// twoHosts is GitHub as the scale-set client sees it: an API host, and an
// actions service on another host reached with a token of its own.
func twoHosts(t *testing.T, redirectToken bool) (*Forge, *[]string) {
	var actionsSeen []string
	var mu sync.Mutex
	actions := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		actionsSeen = append(actionsSeen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "runnerscalesets") && r.Method == http.MethodGet {
			fmt.Fprint(w, `{"count":1,"value":[{"id":7,"name":"burner-linux-m","runnerGroupId":1,
				"labels":[{"type":"System","name":"burner-linux"},{"type":"System","name":"self-hosted"}],
				"RunnerSetting":{"disableUpdate":true}}]}`)
			return
		}
		w.WriteHeader(404)
	}))
	t.Cleanup(actions.Close)
	web := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/repos/octo/demo/actions/runners/registration-token":
			if redirectToken {
				http.Redirect(w, r, actions.URL+"/steal", http.StatusTemporaryRedirect)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+pat {
				w.WriteHeader(401)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fmt.Fprintf(w, `{"token":"reg-token","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339))
		case "/api/v3/actions/runner-registration":
			fmt.Fprintf(w, `{"url":%q,"token":%q}`, actions.URL+"/", fakeJWT())
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(web.Close)
	f := &Forge{
		API:       &Client{Base: web.URL + "/api/v3", HTTP: web.Client(), Token: func(context.Context) (string, error) { return pat, nil }},
		Web:       web.URL,
		Transport: web.Client().Transport, // trusts both test servers
		Backoff:   time.Millisecond,
	}
	return f, &actionsSeen
}

// The scale-set client's requests: the token goes to the API host only, the
// actions service gets its own token, and a redirect that would carry the
// token to the other host is refused before anything is sent.
func TestScaleSetRequestsKeepTheToken(t *testing.T) {
	f, seen := twoHosts(t, false)
	q, err := f.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux", "self-hosted"})
	if err != nil || q.ID != 7 {
		t.Fatalf("%+v %v", q, err)
	}
	if len(*seen) == 0 {
		t.Fatal("the actions service was never asked")
	}
	for _, s := range *seen {
		if strings.Contains(s, pat) {
			t.Fatalf("the token reached the actions service: %s", s)
		}
	}
	f2, seen2 := twoHosts(t, true)
	if _, err := f2.Queue(context.Background(), demo, "burner-linux-m", []string{"burner-linux"}); !errors.Is(err, ErrOtherHost) {
		t.Fatalf("a redirect carrying the token elsewhere: %v", err)
	}
	if len(*seen2) != 0 {
		t.Fatalf("the other host got: %v", *seen2)
	}
}

func TestRunnersAndRemove(t *testing.T) {
	var mu sync.Mutex
	runners := map[int64]bool{}
	for i := int64(1); i <= 130; i++ {
		runners[i] = i == 42 // 42 is busy
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			var id int64
			fmt.Sscanf(r.URL.Path, "/repos/octo/demo/actions/runners/%d", &id)
			busy, ok := runners[id]
			switch {
			case !ok:
				w.WriteHeader(404)
			case busy:
				w.WriteHeader(422)
				fmt.Fprint(w, `{"message":"Bad request - Runner \"r42\" is still running a job\""}`)
			default:
				delete(runners, id)
				w.WriteHeader(204)
			}
			return
		}
		page := 1
		fmt.Sscan(r.URL.Query().Get("page"), &page)
		var list []map[string]any
		for i := int64((page-1)*100 + 1); i <= int64(page*100) && i <= 130; i++ {
			if busy, ok := runners[i]; ok {
				list = append(list, map[string]any{"id": i, "name": fmt.Sprintf("r%d", i), "status": "online", "busy": busy})
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"total_count": len(runners), "runners": list})
	}))
	defer srv.Close()
	f := &Forge{API: &Client{Base: srv.URL, HTTP: srv.Client(), Token: func(context.Context) (string, error) { return pat, nil }}}
	all, err := f.Runners(context.Background(), demo)
	if err != nil || len(all) != 130 {
		t.Fatalf("%d runners over two pages: %v", len(all), err)
	}
	if id, found, err := f.FindRunner(context.Background(), demo, "R121"); !found || id != 121 || err != nil {
		t.Fatal(id, found, err)
	}
	if err := f.RemoveRunner(context.Background(), demo, 7); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveRunner(context.Background(), demo, 7); err != nil {
		t.Fatalf("gone already: %v", err)
	}
	if err := f.RemoveRunner(context.Background(), demo, 42); !errors.Is(err, ledger.ErrRunnerBusy) {
		t.Fatalf("busy: %v", err)
	}
	// Through the ledger's interface, by owner/name.
	if err := f.LedgerRunners().RemoveRunner(context.Background(), "octo/demo", 8); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := f.LedgerRunners().FindRunner(context.Background(), "octo/demo", "r8"); found {
		t.Fatal("still there")
	}
}

// The token rule for the adapter's REST calls: a redirect elsewhere of a
// listing or a removal is refused before anything reaches the other host.
func TestRESTCallsKeepTheToken(t *testing.T) {
	var otherSeen int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { otherSeen++ }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	f := &Forge{API: &Client{Base: srv.URL, HTTP: &http.Client{}, Token: func(context.Context) (string, error) { return pat, nil }}}
	if _, err := f.Runners(context.Background(), demo); !errors.Is(err, ErrOtherHost) {
		t.Errorf("list: %v", err)
	}
	if err := f.RemoveRunner(context.Background(), demo, 1); !errors.Is(err, ErrOtherHost) {
		t.Errorf("remove: %v", err)
	}
	if otherSeen != 0 {
		t.Fatalf("the other host was asked %d times", otherSeen)
	}
}

var _ forge.Forge = (*Forge)(nil)
