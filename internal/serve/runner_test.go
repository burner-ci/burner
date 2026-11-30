package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/attention"
	"github.com/burner-ci/burner/internal/runner"
)

// fakeReleases is GitHub's release API and the registry, with the newest
// release settable, or down.
type fakeReleases struct {
	mu        sync.Mutex
	version   string
	published time.Time
	down      bool
}

func (f *fakeReleases) Get(_ context.Context, path string, v any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return errors.New("GitHub doesn't answer")
	}
	sum := strings.Repeat("a", 64)
	body := fmt.Sprintf(`{"tag_name":"v%s","published_at":%q,"assets":[
		{"name":"actions-runner-linux-arm64-%[1]s.tar.gz","browser_download_url":"https://github.com/actions/runner/releases/download/v%[1]s/actions-runner-linux-arm64-%[1]s.tar.gz","size":1,"digest":"sha256:%[3]s"},
		{"name":"actions-runner-linux-x64-%[1]s.tar.gz","browser_download_url":"https://github.com/actions/runner/releases/download/v%[1]s/actions-runner-linux-x64-%[1]s.tar.gz","size":1,"digest":"sha256:%[3]s"},
		{"name":"actions-runner-osx-arm64-%[1]s.tar.gz","browser_download_url":"https://github.com/actions/runner/releases/download/v%[1]s/actions-runner-osx-arm64-%[1]s.tar.gz","size":1,"digest":"sha256:%[3]s"}]}`,
		f.version, f.published.Format(time.RFC3339), sum)
	return json.Unmarshal([]byte(body), v)
}

func registry(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Write([]byte(`{"token":"t"}`))
			return
		}
		v := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat(string("0123456789"[len(v)%10]), 63)+v[len(v)-1:])
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRunnerWatch(t *testing.T) {
	rel := &fakeReleases{version: "2.338.2", published: time.Now().Add(-24 * time.Hour)}
	reg := registry(t)
	att := attention.New(nil, nil)
	now := time.Now()
	var pulled []string
	pullFails := false
	w := &runnerWatch{state: filepath.Join(t.TempDir(), "runner.json"), gh: rel, reg: runner.Images{Base: reg.URL},
		att: att, log: t.Logf, now: func() time.Time { return now },
		ready: func(_ context.Context, img string) error {
			if pullFails {
				return errors.New("the registry refuses")
			}
			pulled = append(pulled, img)
			return nil
		}}
	first, err := w.check(context.Background())
	if err != nil || !strings.Contains(first, ":2.338.2@sha256:") || len(pulled) != 1 {
		t.Fatalf("%q %v %v", first, err, pulled)
	}
	// A check that fails: not an error, the runner in use stays.
	rel.down = true
	if img, err := w.check(context.Background()); err != nil || img != first {
		t.Fatalf("a failed check: %q %v", img, err)
	}
	// A newer release: pulled, then used.
	rel.down = false
	rel.version = "2.339.0"
	img, err := w.check(context.Background())
	if err != nil || !strings.Contains(img, ":2.339.0@") || pulled[len(pulled)-1] != img {
		t.Fatalf("a newer runner: %q %v %v", img, err, pulled)
	}
	// One that can't be pulled: the one in use stays, and it is on the list
	// once the release is 21 days old.
	rel.version, rel.published = "2.340.0", now.Add(-22*24*time.Hour)
	pullFails = true
	if got, _ := w.check(context.Background()); got != img {
		t.Fatalf("a runner that can't be pulled was used: %q", got)
	}
	if items := att.Items(); len(items) != 1 || items[0].Key != "runner" {
		t.Fatalf("attention: %+v", items)
	}
	pullFails = false
	w.check(context.Background())
	if len(att.Items()) != 0 {
		t.Fatalf("still on the list: %+v", att.Items())
	}
	// Releases that can't be checked for 21 days: on the list.
	rel.down = true
	now = now.Add(22 * 24 * time.Hour)
	w.check(context.Background())
	if items := att.Items(); len(items) != 1 || !strings.Contains(items[0].Cause, "hasn't been able to check") {
		t.Fatalf("attention: %+v", items)
	}
	// What was learned is kept: a burner started later knows the runner.
	w2 := &runnerWatch{state: w.state, gh: rel, reg: runner.Images{Base: reg.URL}, att: att, log: t.Logf,
		now: time.Now, ready: w.ready}
	if got, err := w2.check(context.Background()); err != nil || got != w.status().Image {
		t.Fatalf("after a restart, with GitHub down: %q %v", got, err)
	}
	// No runner known and none to be had: an error.
	w3 := &runnerWatch{state: filepath.Join(t.TempDir(), "runner.json"), gh: rel, reg: runner.Images{Base: reg.URL},
		att: att, log: t.Logf, now: time.Now, ready: w.ready}
	if _, err := w3.check(context.Background()); err == nil {
		t.Fatal("no runner, and no error")
	}
}
