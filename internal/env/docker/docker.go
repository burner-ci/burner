// Package docker is the linux environment: a job runs in a fresh container,
// behind section 10's network rule, and everything of it goes when it ends.
//
// One instance is three objects, all named from its handle and labelled with
// it: a bridge network (the handle), a holder container that sets the firewall
// and owns the network namespace (handle + "-holder"), and the job's container
// (the handle), which joins the holder's namespace without the capability to
// change it. burner acts only on objects whose exact name and label both match
// a handle the ledger holds, and removes them by the ID it just inspected: never
// by a pattern, never a prune, never a list-and-delete.
package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/burner-ci/burner/internal/env"
)

// Label names.
const (
	LabelHandle = "io.burner.handle"
	LabelRole   = "io.burner.role"
	LabelImage  = "io.burner.image"
)

// AlpineRef is the holder's base image, by digest: Alpine 3.22, as published on
// 2026-11-29.
const AlpineRef = "docker.io/library/alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f"

// The addresses a job may not reach (section 10): everything that isn't public.
var blocked = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "255.255.255.255/32",
}

// RuleScript is what the holder runs: the firewall first, and only then the
// mark that says it is in place. Exported for the tests that prove it.
func RuleScript() string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString("iptables -w -P INPUT DROP\n")
	b.WriteString("iptables -w -A INPUT -i lo -j ACCEPT\n")
	b.WriteString("iptables -w -A INPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT\n")
	b.WriteString("iptables -w -P FORWARD DROP\n")
	// Docker's resolver answers on 127.0.0.11, over lo: names still resolve.
	b.WriteString("iptables -w -A OUTPUT -o lo -j ACCEPT\n")
	for _, n := range blocked {
		fmt.Fprintf(&b, "iptables -w -A OUTPUT -d %s -j REJECT\n", n)
	}
	b.WriteString("[ \"$(cat /proc/sys/net/ipv6/conf/all/disable_ipv6)\" = 1 ]\n")
	b.WriteString("touch /run/burner-ready\n")
	b.WriteString("exec sleep 2147483647\n")
	return b.String()
}

// Options are the environment's settings.
type Options struct {
	Memory    string // --memory, e.g. "4g"
	CPUs      string // --cpus, e.g. "2"
	PidsLimit int
	// HolderScript replaces RuleScript, for tests that need it to fail.
	HolderScript string
	// ReadyTimeout bounds the wait for the holder's rule.
	ReadyTimeout time.Duration
	// Docker runs the docker CLI; nil is the real one.
	Docker Runner
}

// Docker is the environment.
type Docker struct {
	o Options
}

var _ env.Environment = (*Docker)(nil)

// New is a Docker environment.
func New(o Options) *Docker {
	if o.Memory == "" {
		o.Memory = "4g"
	}
	if o.CPUs == "" {
		o.CPUs = "2"
	}
	if o.PidsLimit == 0 {
		o.PidsLimit = 4096
	}
	if o.HolderScript == "" {
		o.HolderScript = RuleScript()
	}
	if o.ReadyTimeout == 0 {
		o.ReadyTimeout = 30 * time.Second
	}
	if o.Docker == nil {
		o.Docker = CLI{}
	}
	return &Docker{o: o}
}

// Runner runs one docker command. extraEnv reaches the docker process only
// (for docker exec -e NAME, whose value it takes from there), never argv.
type Runner interface {
	Run(ctx context.Context, args []string, extraEnv []string, stdin io.Reader, stdout io.Writer) (stderr string, err error)
}

// CLI is the docker command, run with a short, explicit environment.
type CLI struct{}

func (CLI) Run(ctx context.Context, args []string, extraEnv []string, stdin io.Reader, stdout io.Writer) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	for _, k := range []string{"PATH", "HOME", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = stdin
	var errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &errOut
	err := cmd.Run()
	return errOut.String(), err
}

func (d *Docker) run(ctx context.Context, args ...string) (string, error) {
	var out bytes.Buffer
	errOut, err := d.o.Docker.Run(ctx, args, nil, nil, &out)
	if err != nil {
		return "", &dockerError{args: args, stderr: strings.TrimSpace(errOut), err: err}
	}
	return strings.TrimSpace(out.String()), nil
}

type dockerError struct {
	args   []string
	stderr string
	err    error
}

func (e *dockerError) Error() string {
	msg := e.stderr
	if len(msg) > 400 {
		msg = msg[:400]
	}
	return fmt.Sprintf("docker %s: %v: %s", strings.Join(e.args[:min(2, len(e.args))], " "), e.err, msg)
}

func (e *dockerError) Unwrap() error { return e.err }

func notFound(err error) bool {
	var de *dockerError
	return errors.As(err, &de) && (strings.Contains(de.stderr, "No such") || strings.Contains(de.stderr, "not found"))
}

var handleRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func holderName(h string) string { return h + "-holder" }

// HolderImage is the holder's image, built once from AlpineRef with the
// firewall tool, and named for what it was built from.
func HolderImage() string {
	sum := sha256.Sum256([]byte(holderDockerfile))
	return "burner-holder:" + hex.EncodeToString(sum[:])[:12]
}

const holderDockerfile = "FROM " + AlpineRef + "\nRUN apk add --no-cache iptables ip6tables\n"

// Profile says what a linux container is.
func (d *Docker) Profile(template string) (env.Profile, error) {
	if err := checkTemplate(template); err != nil {
		return env.Profile{}, err
	}
	arch := map[string]string{"arm64": "ARM64", "amd64": "X64"}[runtime.GOARCH]
	if arch == "" {
		return env.Profile{}, fmt.Errorf("no runner for this machine's architecture (%s)", runtime.GOARCH)
	}
	return env.Profile{OS: "Linux", Arch: arch, Pool: "linux", User: "runner", RunnerDir: "/home/runner",
		Shell: []string{"bash", "-lc"}}, nil
}

// checkTemplate takes an image by digest only: a tag can move.
func checkTemplate(t string) error {
	if !strings.Contains(t, "@sha256:") && !(strings.HasPrefix(t, "sha256:") && len(t) == 71) {
		return fmt.Errorf("the image %q is not named by its digest (name@sha256:…)", t)
	}
	return nil
}

// Ready says why the template can't take a job: Docker not answering, the
// runner image missing and not to be had, the holder image not buildable.
func (d *Docker) Ready(ctx context.Context, template string) error {
	if err := checkTemplate(template); err != nil {
		return err
	}
	if _, err := d.run(ctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("Docker doesn't answer: %w", err)
	}
	if _, err := d.run(ctx, "image", "inspect", "--format", "{{.Id}}", template); err != nil {
		if !notFound(err) {
			return err
		}
		// Pulled by digest: Docker checks what it gets against it.
		if _, err := d.run(ctx, "pull", "--quiet", template); err != nil {
			return fmt.Errorf("the runner image %s can't be had: %w", template, err)
		}
	}
	if _, err := d.run(ctx, "image", "inspect", "--format", "{{.Id}}", HolderImage()); err != nil {
		if !notFound(err) {
			return err
		}
		var out bytes.Buffer
		errOut, err := d.o.Docker.Run(ctx, []string{"build", "--quiet", "--label", LabelImage + "=holder",
			"--tag", HolderImage(), "-"}, nil, strings.NewReader(holderDockerfile), &out)
		if err != nil {
			return fmt.Errorf("the firewall holder's image can't be built: %v: %s", err, strings.TrimSpace(errOut))
		}
	}
	return nil
}

type object struct {
	id, label string
}

// inspect looks at one object by its exact name. ok is false when there is none.
func (d *Docker) inspect(ctx context.Context, kind, name string) (object, bool, error) {
	format := `{{.Id}}|{{index .Config.Labels "` + LabelHandle + `"}}`
	if kind == "network" {
		format = `{{.Id}}|{{index .Labels "` + LabelHandle + `"}}`
	}
	out, err := d.run(ctx, kind, "inspect", "--format", format, "--", name)
	if notFound(err) {
		return object{}, false, nil
	}
	if err != nil {
		return object{}, false, err
	}
	id, label, ok := strings.Cut(out, "|")
	if !ok || id == "" {
		return object{}, false, fmt.Errorf("docker %s inspect %s: unexpected answer %q", kind, name, out)
	}
	o := object{id: id, label: label}
	// A container inspected by a name is the one with exactly that name (Docker
	// matches IDs by prefix too: the label check settles it).
	return o, true, nil
}

// ours is an object of this handle; one with the name but not the label is
// someone else's and is left alone.
func ours(o object, kind, name, handle string) error {
	if o.label != handle {
		return fmt.Errorf("a %s named %s exists, but it isn't burner's instance %s: left alone", kind, name, handle)
	}
	return nil
}

type part struct{ kind, name string }

func parts(handle string) []part {
	return []part{{"container", handle}, {"container", holderName(handle)}, {"network", handle}}
}

// Find says whether anything of the instance exists.
func (d *Docker) Find(ctx context.Context, handle string) (bool, error) {
	if !handleRE.MatchString(handle) {
		return false, fmt.Errorf("invalid handle %q", handle)
	}
	found := false
	for _, p := range parts(handle) {
		o, ok, err := d.inspect(ctx, p.kind, p.name)
		if err != nil {
			return false, err
		}
		if ok {
			if err := ours(o, p.kind, p.name, handle); err != nil {
				return false, err
			}
			found = true
		}
	}
	return found, nil
}

func (d *Docker) labels(handle, role string) []string {
	return []string{"--label", LabelHandle + "=" + handle, "--label", LabelRole + "=" + role}
}

// Create makes the network, the holder with its rule in place, and the job's
// container, idle. If the rule can't be put in place, nothing is left and the
// job doesn't start.
func (d *Docker) Create(ctx context.Context, template, handle string) (id string, err error) {
	if !handleRE.MatchString(handle) {
		return "", fmt.Errorf("invalid handle %q", handle)
	}
	if err := checkTemplate(template); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			if derr := d.Destroy(context.WithoutCancel(ctx), handle, ""); derr != nil {
				err = errors.Join(err, fmt.Errorf("and cleaning up after it: %w", derr))
			}
		}
	}()
	args := append([]string{"network", "create", "--driver", "bridge",
		"--opt", "com.docker.network.bridge.enable_icc=false"}, d.labels(handle, "network")...)
	if _, err := d.run(ctx, append(args, "--", handle)...); err != nil {
		return "", err
	}
	holder := holderName(handle)
	args = append([]string{"run", "--detach", "--name", holder, "--network", handle, "--restart", "no",
		"--cap-add", "NET_ADMIN", "--sysctl", "net.ipv6.conf.all.disable_ipv6=1",
		"--memory", "64m", "--pids-limit", "64"}, d.labels(handle, "holder")...)
	args = append(args, "--entrypoint", "sh", HolderImage(), "-c", d.o.HolderScript)
	if _, err := d.run(ctx, args...); err != nil {
		return "", fmt.Errorf("starting the firewall holder: %w", err)
	}
	if err := d.waitRule(ctx, holder); err != nil {
		return "", err
	}
	// The job: in the holder's namespace, without the capabilities to change it
	// (NET_ADMIN is not given; NET_RAW is taken away), nothing of the host.
	args = append([]string{"create", "--name", handle, "--network", "container:" + holder,
		"--cap-drop", "NET_RAW", "--cap-drop", "NET_ADMIN", "--restart", "no",
		"--memory", d.o.Memory, "--cpus", d.o.CPUs, "--pids-limit", fmt.Sprint(d.o.PidsLimit)},
		d.labels(handle, "job")...)
	args = append(args, "--entrypoint", "sleep", template, "2147483647")
	id, err = d.run(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("creating the job's container: %w", err)
	}
	return id, nil
}

// waitRule waits until the holder says its rule is in place, and checks it.
func (d *Docker) waitRule(ctx context.Context, holder string) error {
	deadline := time.Now().Add(d.o.ReadyTimeout)
	for {
		if _, err := d.run(ctx, "exec", holder, "test", "-f", "/run/burner-ready"); err == nil {
			break
		}
		state, err := d.run(ctx, "container", "inspect", "--format", "{{.State.Status}}", "--", holder)
		if err != nil {
			return err
		}
		if state != "running" {
			logs, _ := d.run(ctx, "logs", "--tail", "20", holder)
			return fmt.Errorf("the network rule couldn't be put in place, so the job doesn't start (the holder %s: %s)",
				state, strings.TrimSpace(logs))
		}
		if time.Now().After(deadline) {
			return errors.New("the network rule wasn't in place in time, so the job doesn't start")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	rules, err := d.run(ctx, "exec", holder, "iptables", "-w", "-S", "OUTPUT")
	if err != nil {
		return fmt.Errorf("reading the network rule back: %w", err)
	}
	for _, n := range blocked {
		if !strings.Contains(rules, "-d "+n+" -j REJECT") {
			return fmt.Errorf("the network rule is incomplete (%s isn't refused), so the job doesn't start", n)
		}
	}
	return nil
}

// Start starts the job's container.
func (d *Docker) Start(ctx context.Context, handle string) error {
	o, ok, err := d.inspect(ctx, "container", handle)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("no instance %s", handle)
	}
	if err := ours(o, "container", handle, handle); err != nil {
		return err
	}
	_, err = d.run(ctx, "start", o.id)
	return err
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Exec runs a command in the job's container. Its environment goes to the
// docker process's own environment and is named, not given, on docker's
// command line.
func (d *Docker) Exec(ctx context.Context, handle string, c env.Command, out io.Writer) (int, error) {
	o, ok, err := d.inspect(ctx, "container", handle)
	if err != nil {
		return -1, err
	}
	if !ok {
		return -1, fmt.Errorf("no instance %s", handle)
	}
	if err := ours(o, "container", handle, handle); err != nil {
		return -1, err
	}
	args := []string{"exec"}
	if c.Stdin != nil {
		args = append(args, "--interactive")
	}
	if c.User != "" {
		args = append(args, "--user", c.User)
	}
	if c.Dir != "" {
		args = append(args, "--workdir", c.Dir)
	}
	var extra []string
	keys := make([]string, 0, len(c.Env))
	for k := range c.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !envNameRE.MatchString(k) {
			return -1, fmt.Errorf("invalid environment name %q", k)
		}
		args = append(args, "--env", k)
		extra = append(extra, k+"="+c.Env[k])
	}
	args = append(args, o.id)
	args = append(args, c.Args...)
	errOut, err := d.o.Docker.Run(ctx, args, extra, c.Stdin, out)
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &ee) && ee.ExitCode() >= 0 && ee.ExitCode() < 125:
		return ee.ExitCode(), nil
	default:
		return -1, &dockerError{args: args, stderr: errOut, err: err}
	}
}

// Destroy removes the job's container, the holder and the network, each found
// by its exact name, checked to be this instance's, and removed by its ID.
func (d *Docker) Destroy(ctx context.Context, handle, instanceID string) error {
	if !handleRE.MatchString(handle) {
		return fmt.Errorf("invalid handle %q", handle)
	}
	var errs []error
	for _, p := range parts(handle) {
		o, ok, err := d.inspect(ctx, p.kind, p.name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue // gone already
		}
		if err := ours(o, p.kind, p.name, handle); err != nil {
			errs = append(errs, err)
			continue
		}
		if p.kind == "container" && p.name == handle && instanceID != "" && o.id != instanceID {
			errs = append(errs, fmt.Errorf("the container %s is %s, not the instance's %s: left alone", handle, o.id, instanceID))
			continue
		}
		if p.kind == "container" {
			_, err = d.run(ctx, "rm", "--force", "--volumes", o.id)
		} else {
			_, err = d.run(ctx, "network", "rm", o.id)
		}
		if err != nil && !notFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
