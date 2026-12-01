package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/engine"
)

type fakeService struct {
	follow chan string
	stops  []string
}

func (f *fakeService) Stop(mode string) error {
	f.stops = append(f.stops, mode)
	if mode == StopIdle {
		return fmt.Errorf("%w: octo/demo (burner-linux-abc)", engine.ErrBusy)
	}
	return nil
}

func (f *fakeService) Status() Status                   { return Status{Format: Format, Machine: "m1", PID: 7} }
func (f *fakeService) Logs(n int) []string              { return []string{"a", "b", "c"}[3-min(n, 3):] }
func (f *fakeService) Envs() []Env                      { return []Env{{Name: "linux", Built: true}} }
func (f *fakeService) EnvCheck(context.Context) []Check { return []Check{{Name: "docker", OK: true}} }
func (f *fakeService) Doctor(context.Context) []Check   { return []Check{{Name: "sign-in", OK: true}} }
func (f *fakeService) Follow() (<-chan string, func()) {
	return f.follow, func() {}
}

// A short directory: a socket's path has a length limit (104 on macOS).
func shortDir(t *testing.T) string {
	d, err := os.MkdirTemp("/tmp", "bapi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestServeAndAsk(t *testing.T) {
	dir := shortDir(t)
	c := Dial(dir)
	if _, err := c.Status(context.Background()); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("no burner: %v", err)
	}
	ln, err := Listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(Socket(dir))
	di, _ := os.Stat(dir)
	if fi.Mode().Perm() != 0o600 || di.Mode().Perm() != 0o700 {
		t.Fatalf("socket %o, directory %o", fi.Mode().Perm(), di.Mode().Perm())
	}
	if _, err := Listen(dir); !errors.Is(err, ErrRunning) {
		t.Fatalf("a second burner on the socket: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fs := &fakeService{follow: make(chan string, 4)}
	go Serve(ctx, ln, fs)
	s, err := c.Status(context.Background())
	if err != nil || s.Machine != "m1" || s.PID != 7 {
		t.Fatalf("%+v %v", s, err)
	}
	if l, err := c.Logs(context.Background(), 2); err != nil || strings.Join(l, ",") != "b,c" {
		t.Fatalf("%q %v", l, err)
	}
	if e, err := c.Envs(context.Background()); err != nil || len(e) != 1 {
		t.Fatal(e, err)
	}
	fs.follow <- "d"
	close(fs.follow)
	var out bytes.Buffer
	if err := c.Follow(context.Background(), 1, &out); err != nil || out.String() != "c\nd\n" {
		t.Fatalf("%q %v", out.String(), err)
	}
}

// A socket a burner left when it ended is replaced.
func TestStaleSocketReplaced(t *testing.T) {
	dir := shortDir(t)
	ln, err := Listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*peerListener).Listener.(interface{ SetUnlinkOnClose(bool) }).SetUnlinkOnClose(false)
	ln.Close()
	if _, err := os.Stat(Socket(dir)); err != nil {
		t.Fatal("no socket left to test with")
	}
	ln2, err := Listen(dir)
	if err != nil {
		t.Fatalf("a stale socket: %v", err)
	}
	ln2.Close()
}

// A newer burner's answers are refused, in words.
func TestNewerFormatRefused(t *testing.T) {
	resp := &http.Response{Header: http.Header{"Burner-Format": {"2"}}}
	if err := checkFormat(resp); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatal(err)
	}
	if err := checkFormat(&http.Response{Header: http.Header{}}); err == nil {
		t.Fatal("no format taken")
	}
}

var _ = time.Second

// The client checks the format of every answer: a newer burner's is refused.
func TestClientRefusesNewerFormat(t *testing.T) {
	dir := shortDir(t)
	ln, err := Listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Burner-Format", "2")
		w.Write([]byte(`{"format":2,"data":{}}`))
	})}
	go srv.Serve(ln)
	defer srv.Close()
	if _, err := Dial(dir).Status(context.Background()); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatal(err)
	}
}

// A stop is asked, and one refused for a job under way says which.
func TestStop(t *testing.T) {
	dir := shortDir(t)
	ln, err := Listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fs := &fakeService{}
	go Serve(ctx, ln, fs)
	c := Dial(dir)
	if err := c.Stop(context.Background(), StopWait); err != nil {
		t.Fatal(err)
	}
	err = c.Stop(context.Background(), StopIdle)
	if !errors.Is(err, ErrBusy) || !strings.Contains(err.Error(), "octo/demo (burner-linux-abc)") || strings.Count(err.Error(), "under way") != 1 {
		t.Fatal(err)
	}
	if err := c.Stop(context.Background(), "now"); err == nil {
		t.Fatal("an unknown mode taken")
	}
	if strings.Join(fs.stops, ",") != "wait,idle" {
		t.Fatal(fs.stops)
	}
	if err := Dial(shortDir(t)).Stop(context.Background(), StopWait); !errors.Is(err, ErrNotRunning) {
		t.Fatal(err)
	}
}

// A state folder whose path is too long for a socket is said as that, not as
// another burner answering.
func TestListenPathTooLong(t *testing.T) {
	if maxSocketPath == 0 {
		t.Skip("no limit known on this system")
	}
	dir := filepath.Join(t.TempDir(), strings.Repeat("a-long-folder-name/", 8))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := Listen(dir)
	if !errors.Is(err, ErrSocketPath) || errors.Is(err, ErrRunning) || !strings.Contains(err.Error(), "XDG_STATE_HOME") {
		t.Fatalf("got %v", err)
	}
}

func TestExpiryWords(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for d, want := range map[time.Duration]string{-time.Hour: "expired on", 30 * time.Minute: "in less than an hour",
		5 * time.Hour: "in 5 hours", 50 * time.Hour: "in 2 days", 8 * 24 * time.Hour: "in 8 days"} {
		if got := ExpiryWords(now.Add(d), now); !strings.Contains(got, want) {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

// The client says the same of a socket path too long to dial: the system's
// "invalid argument" isn't another burner.
func TestDialPathTooLong(t *testing.T) {
	if maxSocketPath == 0 {
		t.Skip("no limit known on this system")
	}
	dir := filepath.Join(t.TempDir(), strings.Repeat("a-long-folder-name/", 8))
	_, err := Dial(dir).Status(context.Background())
	if !errors.Is(err, ErrSocketPath) || errors.Is(err, ErrNotRunning) {
		t.Fatalf("got %v", err)
	}
}
