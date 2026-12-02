// Package api is burner's local API (section 5): everything that shows the
// service's state goes through it. A Unix socket in the state directory, open
// to the user alone (the socket is 0600 in a 0700 directory, and each
// connection's peer must be the same user), HTTP with JSON over it, and a
// format version in every answer: a client refuses an answer of a newer
// format than its own.
package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/burner-ci/burner/internal/attention"
	"github.com/burner-ci/burner/internal/engine"
	"github.com/burner-ci/burner/internal/ledger"
)

// Format is the version of the API this code speaks.
const Format = 1

// Socket is the API's socket in a state directory.
func Socket(stateDir string) string { return filepath.Join(stateDir, "burner.sock") }

// Status is what `burner status` shows.
type Status struct {
	Format    int       `json:"format"`
	Starting  bool      `json:"starting,omitempty"` // burner runs, and isn't serving yet
	PID       int       `json:"pid"`
	Started   time.Time `json:"started"`
	Machine   string    `json:"machine"`
	Version   string    `json:"version,omitempty"`    // the running binary's version
	Binary    string    `json:"binary,omitempty"`     // the running binary's path
	BinarySum string    `json:"binary_sum,omitempty"` // its SHA-256, at start
	ConfigSum string    `json:"config_sum,omitempty"` // config.toml and repos.toml's, as read at start
	Service   string    `json:"service,omitempty"`    // "launchd", "systemd", or "" in the foreground
	Token     string    `json:"token,omitempty"`      // where the token used last came from: never the token
	// ContainerCPUs and ContainerMemory are what a job's container gets,
	// once known (the CPUs are asked of Docker when a container is made).
	ContainerCPUs   string `json:"container_cpus,omitempty"`
	ContainerMemory string `json:"container_memory,omitempty"`
	// TokenExpires is when that token expires, when GitHub says so.
	TokenExpires time.Time            `json:"token_expires,omitzero"`
	Draining     bool                 `json:"draining,omitempty"` // taking no new job: it stops once those under way end
	Runner       Runner               `json:"runner"`
	Awake        bool                 `json:"awake"`
	Targets      []engine.TargetState `json:"targets"`
	Pools        []Pool               `json:"pools"`
	Attempts     []ledger.Attempt     `json:"attempts"`
	Attention    []attention.Item     `json:"attention"`
	History      []ledger.Entry       `json:"history"`
}

// Runner is the runner burner uses, and what it last learned of releases.
type Runner struct {
	Version   string    `json:"version"`
	Image     string    `json:"image"`
	Latest    string    `json:"latest,omitempty"`
	Checked   time.Time `json:"checked,omitzero"`
	CheckErr  string    `json:"check_error,omitempty"`
	NextCheck time.Time `json:"next_check,omitzero"`
	// ImageWas: the image used before the same version got another digest.
	ImageWas     string    `json:"image_was,omitempty"`
	ImageChanged time.Time `json:"image_changed,omitzero"`
}

// Pool is a pool's size and use.
type Pool struct {
	Name string `json:"name"`
	Size int    `json:"size"`
	Used int    `json:"used"`
}

// Env is an environment of this machine.
type Env struct {
	Name    string `json:"name"`
	Backend string `json:"backend"`
	Pool    string `json:"pool"`
	Size    int    `json:"size"`
	Built   bool   `json:"built"`
	// Here: this machine can run it (a VM environment needs a Mac).
	Here bool `json:"here"`
	// Template is the VM a VM environment clones, as config.toml names it.
	Template string   `json:"template,omitempty"`
	Repos    []string `json:"repos,omitempty"`
}

// Check is one thing env check or doctor looked at.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Service is what the API serves; burner run provides it.
type Service interface {
	Status() Status
	Logs(n int) []string
	Follow() (<-chan string, func())
	Envs() []Env
	EnvCheck(ctx context.Context) []Check
	Doctor(ctx context.Context) []Check
	// Stop: StopWait takes no new job and stops once those under way end;
	// StopIdle does the same, only when no job is under way (else an error
	// wrapping engine.ErrBusy, and nothing changes).
	Stop(mode string) error
}

// Stop modes.
const (
	StopWait = "wait"
	StopIdle = "idle"
)

type answer struct {
	Format int `json:"format"`
	Data   any `json:"data"`
}

// ErrSocketPath is a state folder whose path is too long for the API's socket.
var ErrSocketPath = errors.New("the state folder's path is too long for burner's socket")

// maxSocketPath is the longest path a Unix socket takes: sun_path's size,
// less its end, which is 104 bytes on macOS and 108 on Linux.
var maxSocketPath = map[string]int{"darwin": 103, "linux": 107}[runtime.GOOS]

// ErrRunning is a socket another burner answers on.
var ErrRunning = errors.New("another burner answers on its socket")

// Listen opens the API's socket in stateDir: a socket left by a burner that
// ended is replaced; one another burner answers on is refused.
func Listen(stateDir string) (net.Listener, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return nil, err
	}
	path := Socket(stateDir)
	// A Unix socket's path has a length the system fixes: longer, and
	// nothing can listen on it or connect to it, which would read as
	// "invalid argument", and as another burner holding it.
	if len(path) > maxSocketPath {
		return nil, fmt.Errorf("%w: %s is %d bytes, and a socket's path is %d at most on this system: use a state folder "+
			"with a shorter path (XDG_STATE_HOME)", ErrSocketPath, path, len(path), maxSocketPath)
	}
	c, err := net.DialTimeout("unix", path, time.Second)
	switch {
	case err == nil:
		c.Close()
		return nil, ErrRunning
	case errors.Is(err, syscall.ECONNREFUSED):
		// A socket nobody listens on: left by a burner that ended.
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT):
	default:
		// Something answers, or may: a busy burner is not a stale one.
		return nil, fmt.Errorf("%w (%v)", ErrRunning, err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return &peerListener{Listener: ln}, nil
}

// peerListener lets through only connections from this user.
type peerListener struct{ net.Listener }

func (l *peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uc, ok := c.(*net.UnixConn)
		if !ok {
			c.Close()
			continue
		}
		uid, err := peerUID(uc)
		if err != nil || uid != os.Getuid() {
			c.Close()
			continue
		}
		return c, nil
	}
}

// Serve answers on ln until ctx ends.
func Serve(ctx context.Context, ln net.Listener, s Service) error {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Burner-Format", strconv.Itoa(Format))
		json.NewEncoder(w).Encode(answer{Format: Format, Data: v})
	}
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) { reply(w, s.Status()) })
	mux.HandleFunc("GET /v1/env", func(w http.ResponseWriter, r *http.Request) { reply(w, s.Envs()) })
	mux.HandleFunc("POST /v1/env/check", func(w http.ResponseWriter, r *http.Request) { reply(w, s.EnvCheck(r.Context())) })
	mux.HandleFunc("POST /v1/doctor", func(w http.ResponseWriter, r *http.Request) { reply(w, s.Doctor(r.Context())) })
	mux.HandleFunc("POST /v1/stop", func(w http.ResponseWriter, r *http.Request) {
		mode := r.URL.Query().Get("mode")
		if mode != StopWait && mode != StopIdle {
			w.Header().Set("Burner-Format", strconv.Itoa(Format))
			http.Error(w, "mode is wait or idle", http.StatusBadRequest)
			return
		}
		if err := s.Stop(mode); err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, engine.ErrBusy) {
				code = http.StatusConflict
			}
			w.Header().Set("Burner-Format", strconv.Itoa(Format))
			http.Error(w, err.Error(), code)
			return
		}
		reply(w, true)
	})
	mux.HandleFunc("GET /v1/logs", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		if r.URL.Query().Get("follow") == "" {
			reply(w, s.Logs(n))
			return
		}
		// Followed: the last lines, then each new one, one per line, until
		// the client goes.
		ch, stop := s.Follow()
		defer stop()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Burner-Format", strconv.Itoa(Format))
		fl, _ := w.(http.Flusher)
		for _, l := range s.Logs(n) {
			fmt.Fprintln(w, l)
		}
		if fl != nil {
			fl.Flush()
		}
		for {
			select {
			case l, ok := <-ch:
				if !ok {
					return
				}
				fmt.Fprintln(w, l)
				if fl != nil {
					fl.Flush()
				}
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				return
			}
		}
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// ErrNotRunning is no burner answering: none runs on this machine.
var ErrNotRunning = errors.New("burner isn't running here")

// Client talks to the burner of a state directory.
type Client struct {
	path string
	http *http.Client
}

// Dial is a client of the burner whose state is in stateDir.
func Dial(stateDir string) *Client {
	path := Socket(stateDir)
	return &Client{path: path, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}}}}
}

func (c *Client) do(ctx context.Context, method, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://burner"+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return dialErr(err)
	}
	defer resp.Body.Close()
	if err := checkFormat(resp); err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("burner answered %s", resp.Status)
	}
	a := answer{Data: v}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&a)
}

func checkFormat(resp *http.Response) error {
	f, err := strconv.Atoi(resp.Header.Get("Burner-Format"))
	if err != nil {
		return errors.New("the burner that answered speaks no API format this one knows")
	}
	if f > Format {
		return fmt.Errorf("the burner running here is newer (its API is format %d, this one's %d): use the same binary", f, Format)
	}
	return nil
}

// ErrBusy is a stop refused: a job is under way (the burner's words follow).
var ErrBusy = errors.New("a job is under way")

// Stop asks the running burner to stop (StopWait or StopIdle); it returns
// once asked, not once stopped.
func (c *Client) Stop(ctx context.Context, mode string) error {
	req, err := http.NewRequestWithContext(ctx, "POST", "http://burner/v1/stop?mode="+mode, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return dialErr(err)
	}
	defer resp.Body.Close()
	if err := checkFormat(resp); err != nil {
		return err
	}
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(b))
	if resp.StatusCode == http.StatusConflict {
		return fmt.Errorf("%w: %s", ErrBusy, strings.TrimPrefix(msg, ErrBusy.Error()+": "))
	}
	return fmt.Errorf("burner answered %s: %s", resp.Status, msg)
}

func (c *Client) Status(ctx context.Context) (Status, error) {
	var s Status
	return s, c.do(ctx, "GET", "/v1/status", &s)
}

func (c *Client) Envs(ctx context.Context) ([]Env, error) {
	var e []Env
	return e, c.do(ctx, "GET", "/v1/env", &e)
}

func (c *Client) EnvCheck(ctx context.Context) ([]Check, error) {
	var ch []Check
	return ch, c.do(ctx, "POST", "/v1/env/check", &ch)
}

func (c *Client) Doctor(ctx context.Context) ([]Check, error) {
	var ch []Check
	return ch, c.do(ctx, "POST", "/v1/doctor", &ch)
}

// Logs is the last n lines.
func (c *Client) Logs(ctx context.Context, n int) ([]string, error) {
	var l []string
	return l, c.do(ctx, "GET", "/v1/logs?n="+strconv.Itoa(n), &l)
}

// Follow writes the last n lines, then each new one, to w, until ctx ends or
// burner stops.
func (c *Client) Follow(ctx context.Context, n int, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://burner/v1/logs?follow=1&n="+strconv.Itoa(n), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return dialErr(err)
	}
	defer resp.Body.Close()
	if err := checkFormat(resp); err != nil {
		return err
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		fmt.Fprintln(w, sc.Text())
	}
	if ctx.Err() != nil {
		return nil
	}
	return sc.Err()
}

// dialErr is ErrNotRunning when nothing listens on the socket (none there, or
// one left by a burner that ended); any other failure is said as it is.
func dialErr(err error) error {
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) || errors.Is(err, os.ErrNotExist) {
		return ErrNotRunning
	}
	if errors.Is(err, syscall.EINVAL) {
		// What the system says of a socket path that is too long: no burner
		// could listen there either.
		return fmt.Errorf("%w (XDG_STATE_HOME): %v", ErrSocketPath, err)
	}
	return fmt.Errorf("asking the burner running here: %w", err)
}

// ExpiryWords says when a token ends, for people: its day, and how far off.
func ExpiryWords(at, now time.Time) string {
	left := at.Sub(now)
	day := at.Local().Format("2 January 2006")
	switch {
	case left <= 0:
		return "expired on " + day
	case left < time.Hour:
		return fmt.Sprintf("expires on %s, in less than an hour", day)
	case left < 48*time.Hour:
		return fmt.Sprintf("expires on %s, in %d hours", day, int(left/time.Hour))
	}
	return fmt.Sprintf("expires on %s, in %d days", day, int(left/(24*time.Hour)))
}
