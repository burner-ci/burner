package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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
	// A newer release today doesn't reset how long burner has been behind.
	rel.version, rel.published = "2.341.0", now
	if w.check(context.Background()); len(att.Items()) != 1 {
		t.Fatalf("a newer release cleared it: %+v", att.Items())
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

// The daily check runs on its own, and gives the engine a newer image.
func TestRunnerLoop(t *testing.T) {
	rel := &fakeReleases{version: "2.338.2", published: time.Now()}
	reg := registry(t)
	w := &runnerWatch{state: filepath.Join(t.TempDir(), "runner.json"), gh: rel, reg: runner.Images{Base: reg.URL},
		att: attention.New(nil, nil), log: t.Logf, now: time.Now, every: 20 * time.Millisecond,
		ready: func(context.Context, string) error { return nil }}
	first, _ := w.check(context.Background())
	got := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.loop(ctx, func(img string) { got <- img })
	rel.mu.Lock()
	rel.version = "2.339.0"
	rel.mu.Unlock()
	select {
	case img := <-got:
		if img == first || !strings.Contains(img, ":2.339.0@") {
			t.Fatal(img)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no newer image given")
	}
}

// 20 days behind isn't on the list; 22 is.
func TestBehindBoundary(t *testing.T) {
	att := attention.New(nil, nil)
	now := time.Now()
	w := &runnerWatch{att: att, now: func() time.Time { return now }}
	w.st = runnerState{Version: "2.338.2", Latest: "2.339.0", BehindSince: now.Add(-20 * 24 * time.Hour), Checked: now}
	w.behind(now)
	if len(att.Items()) != 0 {
		t.Fatal("20 days")
	}
	w.st.BehindSince = now.Add(-22 * 24 * time.Hour)
	w.behind(now)
	if len(att.Items()) != 1 {
		t.Fatal("22 days")
	}
}

// For VMs the runner is its release's file for each platform served, kept on
// this machine: had before it is used, and the one in use stays when a newer
// can't be had. With no container environment served, no image is asked for.
func TestRunnerWatchTarballs(t *testing.T) {
	rel := &fakeReleases{version: "2.338.2", published: time.Now().Add(-24 * time.Hour)}
	att := attention.New(nil, nil)
	dir := t.TempDir()
	var fetched []string
	fetchFails := false
	w := &runnerWatch{state: filepath.Join(t.TempDir(), "runner.json"), gh: rel, reg: runner.Images{Base: "http://127.0.0.1:1"},
		att: att, log: t.Logf, now: time.Now, noImage: true, platforms: []string{"osx-arm64", "linux-arm64"}, dir: dir,
		ready: func(context.Context, string) error {
			t.Error("an image was pulled with no container environment served")
			return nil
		},
		fetch: func(_ context.Context, a runner.Asset, d string) (string, error) {
			if fetchFails {
				return "", errors.New("the download broke")
			}
			if d != dir || a.SHA256 != strings.Repeat("a", 64) {
				t.Errorf("fetched %+v into %s", a, d)
			}
			fetched = append(fetched, a.Name)
			p := filepath.Join(d, a.Name)
			os.WriteFile(p, []byte("x"), 0o600)
			return p, nil
		}}
	if _, err := w.tarballFor("osx-arm64"); err == nil {
		t.Fatal("a runner before any was had")
	}
	img, err := w.check(context.Background())
	if err != nil || img != "" || len(fetched) != 2 {
		t.Fatalf("%q %v %v", img, err, fetched)
	}
	tb, err := w.tarballFor("osx-arm64")
	if err != nil || tb.Version != "2.338.2" || tb.SHA256 != strings.Repeat("a", 64) || filepath.Base(tb.Path) != "actions-runner-osx-arm64-2.338.2.tar.gz" {
		t.Fatalf("%+v %v", tb, err)
	}
	if st := w.status(); st.Version != "2.338.2" || st.Image != "" {
		t.Fatalf("%+v", st)
	}
	// Nothing new: the files there are asked for again, which checks them.
	if _, err := w.check(context.Background()); err != nil || len(fetched) != 4 {
		t.Fatalf("%v %v", err, fetched)
	}
	// A newer release whose file can't be had: the one in use stays.
	rel.mu.Lock()
	rel.version = "2.339.0"
	rel.mu.Unlock()
	fetchFails = true
	if _, err := w.check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tb, _ := w.tarballFor("linux-arm64"); tb.Version != "2.338.2" {
		t.Fatalf("a runner that couldn't be had replaced the one in use: %+v", tb)
	}
	if st := w.status(); st.Version != "2.338.2" || !strings.Contains(st.CheckErr, "the download broke") {
		t.Fatalf("%+v", st)
	}
	// Had: used from the next job. The earlier release's file stays while
	// burner serves (a clone may be copying it), and goes at the next start.
	fetchFails = false
	if _, err := w.check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tb, _ := w.tarballFor("osx-arm64"); tb.Version != "2.339.0" {
		t.Fatalf("%+v", tb)
	}
	old := filepath.Join(dir, "actions-runner-osx-arm64-2.338.2.tar.gz")
	if _, err := os.Stat(old); err != nil {
		t.Fatal("the earlier release's file went while burner served")
	}
	again := &runnerWatch{state: w.state, gh: rel, att: att, log: t.Logf, now: time.Now, noImage: true, platforms: w.platforms, dir: dir, fetch: w.fetch}
	if _, err := again.check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err == nil {
		t.Fatal("the earlier release's file was kept at the next start")
	}
	if tb, err := again.tarballFor("osx-arm64"); err != nil || tb.Version != "2.339.0" {
		t.Fatalf("%+v %v", tb, err)
	}
	// What the last burner kept is what env check copies in with no burner
	// running.
	last := lastTarballs(w.st.Tarballs)
	if tb, err := last.tarballFor("osx-arm64"); err != nil || tb.Version != "2.339.0" {
		t.Fatalf("%+v %v", tb, err)
	}
	if _, err := last.tarballFor("linux-x64"); err == nil {
		t.Fatal("a platform never fetched has a runner")
	}
}

// One form that can't be had holds no other back: with the VM's file not to
// be had, the image is, and container jobs run; and the other way round.
func TestRunnerFormsAreHadApart(t *testing.T) {
	rel := &fakeReleases{version: "2.338.2", published: time.Now().Add(-24 * time.Hour)}
	reg := registry(t)
	dir := t.TempDir()
	fetchFails, pullFails := true, false
	w := &runnerWatch{state: filepath.Join(t.TempDir(), "runner.json"), gh: rel, reg: runner.Images{Base: reg.URL},
		att: attention.New(nil, nil), log: t.Logf, now: time.Now, platforms: []string{"osx-arm64"}, dir: dir,
		ready: func(context.Context, string) error {
			if pullFails {
				return errors.New("the registry refuses")
			}
			return nil
		},
		fetch: func(_ context.Context, a runner.Asset, d string) (string, error) {
			if fetchFails {
				return "", errors.New("the download broke")
			}
			p := filepath.Join(d, a.Name)
			os.WriteFile(p, []byte("x"), 0o600)
			return p, nil
		}}
	// A first start: the image is had, the file isn't.
	img, err := w.check(context.Background())
	if err != nil || !strings.Contains(img, ":2.338.2@sha256:") {
		t.Fatalf("a download that failed kept the image back: %q %v", img, err)
	}
	if _, err := w.tarballFor("osx-arm64"); err == nil || !strings.Contains(err.Error(), "the download broke") {
		t.Fatalf("got %v", err)
	}
	if st := w.status(); st.Version != "2.338.2" || !strings.Contains(st.CheckErr, "the download broke") {
		t.Fatalf("%+v", st)
	}
	// The other way: a newer release whose image can't be pulled, and whose
	// file can be had.
	fetchFails, pullFails = false, true
	rel.mu.Lock()
	rel.version = "2.339.0"
	rel.mu.Unlock()
	img2, err := w.check(context.Background())
	if err != nil || img2 != img {
		t.Fatalf("%q %v", img2, err)
	}
	if tb, err := w.tarballFor("osx-arm64"); err != nil || tb.Version != "2.339.0" {
		t.Fatalf("an image that couldn't be pulled kept the VM's runner back: %+v %v", tb, err)
	}
}

// The same release under another digest: taken, logged, shown in status, and
// cleared by a newer release.
func TestRunnerImageDigestChanged(t *testing.T) {
	var mu sync.Mutex
	digest := "sha256:" + strings.Repeat("1", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Write([]byte(`{"token":"t"}`))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Docker-Content-Digest", digest)
	}))
	t.Cleanup(srv.Close)
	rel := &fakeReleases{version: "2.338.2", published: time.Now()}
	var logged []string
	w := &runnerWatch{state: filepath.Join(t.TempDir(), "runner.json"), gh: rel, reg: runner.Images{Base: srv.URL},
		att: attention.New(nil, nil), now: time.Now, ready: func(context.Context, string) error { return nil },
		log: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }}
	first, _ := w.check(context.Background())
	if w.status().ImageWas != "" {
		t.Fatal("a first image isn't a change")
	}
	mu.Lock()
	digest = "sha256:" + strings.Repeat("2", 64)
	mu.Unlock()
	second, _ := w.check(context.Background())
	st := w.status()
	if second == first || st.Image != second || st.ImageWas != first || st.ImageChanged.IsZero() {
		t.Fatalf("%+v", st)
	}
	if !strings.Contains(strings.Join(logged, "\n"), "the runner image of release 2.338.2 changed: now "+second+" (was "+first+")") {
		t.Fatal(logged)
	}
	rel.mu.Lock()
	rel.version = "2.339.0"
	rel.mu.Unlock()
	w.check(context.Background())
	if w.status().ImageWas != "" {
		t.Fatal("a newer release keeps the note")
	}
}

// The image's release, not the runner's: a newer release's image pulled while
// a VM's file of it can't be had, then that image's digest changes, is said.
func TestRunnerImageDigestChangedWhileAFileWaits(t *testing.T) {
	var mu sync.Mutex
	digest := "sha256:" + strings.Repeat("1", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Write([]byte(`{"token":"t"}`))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Docker-Content-Digest", digest)
	}))
	t.Cleanup(srv.Close)
	rel := &fakeReleases{version: "2.338.2", published: time.Now()}
	fileFails := false
	w := &runnerWatch{state: filepath.Join(t.TempDir(), "runner.json"), gh: rel, reg: runner.Images{Base: srv.URL},
		att: attention.New(nil, nil), now: time.Now, ready: func(context.Context, string) error { return nil },
		log: t.Logf, platforms: []string{"linux-arm64"}, dir: t.TempDir(),
		fetch: func(_ context.Context, a runner.Asset, dir string) (string, error) {
			if fileFails {
				return "", errors.New("the download fails")
			}
			return filepath.Join(dir, "f"), nil
		}}
	w.check(context.Background())
	fileFails = true
	rel.mu.Lock()
	rel.version = "2.339.0"
	rel.mu.Unlock()
	mu.Lock()
	digest = "sha256:" + strings.Repeat("2", 64)
	mu.Unlock()
	b, _ := w.check(context.Background())
	if st := w.status(); st.Version != "2.338.2" || st.ImageWas != "" {
		t.Fatalf("a newer release's image isn't a change: %+v", st)
	}
	mu.Lock()
	digest = "sha256:" + strings.Repeat("3", 64)
	mu.Unlock()
	c, _ := w.check(context.Background())
	if st := w.status(); c == b || st.ImageWas != b {
		t.Fatalf("2.339.0's image changed and wasn't said: %+v", st)
	}
}

func TestImageRelease(t *testing.T) {
	for ref, want := range map[string]string{
		"ghcr.io/actions/actions-runner:2.338.2@sha256:" + strings.Repeat("a", 64): "2.338.2",
		"localhost:5000/actions-runner@sha256:" + strings.Repeat("a", 64):          "",
		"": "",
	} {
		if got := imageRelease(ref); got != want {
			t.Errorf("%q: %q, want %q", ref, got, want)
		}
	}
}
