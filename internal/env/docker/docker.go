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
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/burner-ci/burner/internal/disk"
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

// The addresses a job may not reach (section 10): everything that isn't
// public, and Azure's host address, which is public but answers only the
// machine it runs on.
var blocked = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "255.255.255.255/32",
	"168.63.129.16/32",
}

// ruleListing is the rule as `iptables -S` prints it once in place: all of the
// filter table, and nothing else.
func ruleListing(host ...string) string {
	var b strings.Builder
	b.WriteString("-P INPUT DROP\n-P FORWARD DROP\n-P OUTPUT ACCEPT\n")
	b.WriteString("-A INPUT -i lo -j ACCEPT\n")
	b.WriteString("-A INPUT -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n")
	b.WriteString("-A OUTPUT -o lo -j ACCEPT\n")
	for _, n := range append(slices.Clone(blocked), host...) {
		fmt.Fprintf(&b, "-A OUTPUT -d %s -j REJECT --reject-with icmp-port-unreachable\n", n)
	}
	return b.String()
}

// RuleScript is what the holder runs: the firewall first, and only then the
// mark that says it is in place. Exported for the tests that prove it.
func RuleScript(host ...string) string {
	var b strings.Builder
	b.WriteString("set -eu\n")
	b.WriteString("iptables -w -P INPUT DROP\n")
	b.WriteString("iptables -w -A INPUT -i lo -j ACCEPT\n")
	b.WriteString("iptables -w -A INPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT\n")
	b.WriteString("iptables -w -P FORWARD DROP\n")
	// Docker's resolver answers on 127.0.0.11, over lo: names still resolve.
	b.WriteString("iptables -w -A OUTPUT -o lo -j ACCEPT\n")
	for _, n := range append(slices.Clone(blocked), host...) {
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
	// User is the account the job's container runs as, and commands with it:
	// the runner image's "runner" unless set.
	User string
	// HolderScript replaces RuleScript, for tests that need it to fail.
	HolderScript string
	// HostAddrs lists the host's own addresses, asked at each Create: the
	// public ones are refused too (a server's own address isn't in any
	// non-public range). Nil is the machine's interfaces.
	HostAddrs func() ([]net.IP, error)
	// ReadyTimeout bounds the wait for the holder's rule.
	ReadyTimeout time.Duration
	// StopGrace is how long a stopped command's processes have to end after
	// SIGINT before they are killed (10 s): the runner ends its job then, and
	// tells GitHub.
	StopGrace time.Duration
	// Docker runs the docker CLI; nil is the real one.
	Docker Runner
	// Places is the containers pool's size: with CPUs not set, a job's
	// container gets Docker's CPUs divided among them (Share), asked of
	// Docker the first time a container is made, not before.
	Places int
	// MinFree is the room a job's container needs on the disk Docker keeps
	// its containers on, in bytes: with less, Ready fails, and no instance is
	// made (section 6). 0 doesn't ask.
	MinFree uint64
	// Free says how much room that disk has; nil asks Docker.
	Free func(ctx context.Context) (uint64, error)

	// noIPv6Sysctl leaves IPv6 on in the holder, for the test that proves no
	// job starts then.
	noIPv6Sysctl bool
}

// Docker is the environment.
type Docker struct {
	o Options

	mu       sync.Mutex
	holderID string // the holder image's ID, as Ready found or built it
	cpus     string // a container's CPUs, once known
}

var _ env.Environment = (*Docker)(nil)

// New is a Docker environment.
func New(o Options) *Docker {
	if o.Memory == "" {
		o.Memory = "4g"
	}

	if o.PidsLimit == 0 {
		o.PidsLimit = 4096
	}
	if o.User == "" {
		o.User = "runner"
	}
	if o.HostAddrs == nil {
		o.HostAddrs = interfaceAddrs
	}
	if o.ReadyTimeout == 0 {
		o.ReadyTimeout = 30 * time.Second
	}
	if o.Docker == nil {
		o.Docker = CLI{}
	}
	return &Docker{o: o}
}

// CPUs is how many CPUs Docker's machine has: on a Mac, Docker's own VM.
func (d *Docker) CPUs(ctx context.Context) (int, error) {
	out, err := d.run(ctx, "info", "--format", "{{.NCPU}}")
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("docker info gives %q for its CPUs", out)
	}
	return n, nil
}

// Limits is what a job's container may use, as docker run takes them: the
// CPUs set, else the share of Docker's (asked once), else 2.
func (d *Docker) Limits(ctx context.Context) (cpus, memory string) {
	d.mu.Lock()
	known := d.cpus
	d.mu.Unlock()
	if known != "" {
		return known, d.o.Memory
	}
	// What Docker has: a container can't be given more (docker run refuses
	// it), set or shared. Asked without the lock: status reads the limits
	// while this may wait on Docker.
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	n, err := d.CPUs(cctx)
	cancel()
	var c string
	switch {
	case err != nil:
		// Not known now: what was set, else 2, for this container; asked
		// again for the next.
		return cmpOr(d.o.CPUs, "2"), d.o.Memory
	case d.o.CPUs != "":
		c = d.o.CPUs
		if set, perr := strconv.ParseFloat(d.o.CPUs, 64); perr == nil && set > float64(n) {
			c = strconv.Itoa(n)
		}
	case d.o.Places > 0:
		c = Share(n, d.o.Places)
	default:
		c = strconv.Itoa(min(2, n))
	}
	d.mu.Lock()
	d.cpus = c
	d.mu.Unlock()
	return c, d.o.Memory
}

// KnownLimits is what a job's container gets, as far as known now, without
// asking Docker: the CPUs are "" until they are.
func (d *Docker) KnownLimits() (cpus, memory string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cpus, d.o.Memory
}

// Share is a container's CPUs when the user set none: Docker's divided among
// the pool's places, and at least 2.
func Share(dockerCPUs, places int) string {
	if places < 1 {
		places = 1
	}
	return strconv.Itoa(min(dockerCPUs, max(2, dockerCPUs/places)))
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Runner runs one docker command. extraEnv reaches the docker process only
// (for docker exec -e NAME, whose value it takes from there), never argv.
type Runner interface {
	Run(ctx context.Context, args []string, extraEnv []string, stdin io.Reader, stdout, stderr io.Writer) error
}

// cliEnv is what the docker command gets of burner's environment.
var cliEnv = []string{"PATH", "HOME", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY"}

// reservedEnv is a name a command's environment can't take: the docker
// command would read it as its own, and go to another daemon or elsewhere.
func reservedEnv(name string) bool {
	u := strings.ToUpper(name)
	switch u {
	case "PATH", "HOME", "TMPDIR", "SHELL", "USER", "NO_PROXY":
		return true
	}
	for _, p := range []string{"DOCKER_", "BUILDX_", "BUILDKIT_", "COMPOSE_", "GO", "LD_", "DYLD_", "SSL_", "SSH_", "XDG_", "CGO_"} {
		if strings.HasPrefix(u, p) {
			return true
		}
	}
	return strings.HasSuffix(u, "_PROXY")
}

// CLI is the docker command, run with a short, explicit environment.
type CLI struct{}

func (CLI) Run(ctx context.Context, args []string, extraEnv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	for _, k := range cliEnv {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = stdin
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// A stdin that never ends mustn't hold Run after docker is gone.
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

// tail keeps the last bytes written to it, for an error message.
type tail struct {
	b   []byte
	max int
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append(t.b[:0], t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string { return string(t.b) }

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// maxAnswer bounds what burner takes in of a docker command's output: some of
// it comes from inside an instance.
const maxAnswer = 1 << 20

type capped struct {
	b   bytes.Buffer
	max int
}

var errTooLong = errors.New("docker's answer is too long")

func (c *capped) Write(p []byte) (int, error) {
	if c.b.Len()+len(p) > c.max {
		return 0, errTooLong
	}
	return c.b.Write(p)
}

func (d *Docker) run(ctx context.Context, args ...string) (string, error) {
	out := &capped{max: maxAnswer}
	errOut := &tail{max: 4096}
	if err := d.o.Docker.Run(ctx, args, nil, nil, out, errOut); err != nil {
		return "", &dockerError{args: args, stderr: strings.TrimSpace(errOut.String()), err: err}
	}
	return strings.TrimSpace(out.b.String()), nil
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

// notFound is Docker saying that this object, by this name or ID, doesn't
// exist: its whole answer, and nothing else. Any other failure (Docker not
// answering, a context or a daemon that isn't there) leaves the object owed.
func notFound(err error, kind, name string) bool {
	var de *dockerError
	if !errors.As(err, &de) {
		return false
	}
	msg := strings.TrimPrefix(strings.TrimPrefix(de.stderr, "Error: "), "Error response from daemon: ")
	if kind == "image" {
		// Docker names a docker.io image back by its short form (alpine:3.22@…):
		// any one-line "no such image" will do, the worst of it being a pull.
		return strings.HasPrefix(msg, "No such image: ") && !strings.Contains(msg, "\n")
	}
	switch msg {
	case "No such " + kind + ": " + name, "No such object: " + name:
		return true
	case kind + " " + name + " not found": // docker network inspect and rm, before 25
		return kind == "network"
	}
	return false
}

// A handle is the ledger's prefix, a hyphen and a random part: never all hex
// digits, so Docker can't take it for the prefix of another object's ID.
var handleRE = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)+$`)

func validHandle(h string) bool { return len(h) <= 63 && handleRE.MatchString(h) }

var idRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func holderName(h string) string { return h + "-holder" }

// HolderRef is the holder's image as the project publishes it, by digest:
// every burner runs the same holder, and Docker checks what it pulls against
// the digest. Empty until the image is first published; a burner built so
// builds the image itself from holderDockerfile, and the release workflow
// refuses to release it.
const HolderRef = "ghcr.io/burner-ci/burner-holder@sha256:84fef392652cb1cfb937d6d660566897d4dd99380f58758dc060e6c16c821f75"

// HolderImage is the holder's image: HolderRef, or, without one, the image
// built here from holderDockerfile and named for its text.
func HolderImage() string {
	if HolderRef != "" {
		return HolderRef
	}
	sum := sha256.Sum256([]byte(holderDockerfile))
	return "burner-holder:" + hex.EncodeToString(sum[:])[:12]
}

// holderDockerfile is the image's recipe, the one the project's image is
// built from.
//
//go:embed holder.Dockerfile
var holderDockerfile string

// Profile says what a linux container is.
func (d *Docker) Profile(template string) (env.Profile, error) {
	if err := checkTemplate(template); err != nil {
		return env.Profile{}, err
	}
	arch := map[string]string{"arm64": "ARM64", "amd64": "X64"}[runtime.GOARCH]
	if arch == "" {
		return env.Profile{}, fmt.Errorf("no runner for this machine's architecture (%s)", runtime.GOARCH)
	}
	return env.Profile{OS: "Linux", Arch: arch, Pool: "linux", User: d.o.User, RunnerDir: "/home/runner",
		Shell: []string{"bash", "-lc"}}, nil
}

// checkTemplate takes an image by digest only: a tag can move.
func checkTemplate(t string) error {
	if strings.HasPrefix(t, "-") || strings.ContainsAny(t, " \t\n") {
		return fmt.Errorf("the image %q is not an image name", t)
	}
	if !strings.Contains(t, "@sha256:") && !(strings.HasPrefix(t, "sha256:") && len(t) == 71) {
		return fmt.Errorf("the image %q is not named by its digest (name@sha256:…)", t)
	}
	return nil
}

// Have makes sure the runner image is here, pulling it when it isn't: by its
// digest, which Docker checks what it gets against.
func (d *Docker) Have(ctx context.Context, template string) error {
	if err := checkTemplate(template); err != nil {
		return err
	}
	if _, err := d.run(ctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("Docker doesn't answer: %w", err)
	}
	if _, err := d.run(ctx, "image", "inspect", "--format", "{{.Id}}", template); err != nil {
		if !notFound(err, "image", template) {
			return err
		}
		if _, err := d.run(ctx, "pull", "--quiet", template); err != nil {
			return fmt.Errorf("the runner image %s can't be had: %w", template, err)
		}
	}
	return nil
}

// Ready says why the template can't take a job: Docker not answering, the
// runner image missing and not to be had, the holder image not buildable.
func (d *Docker) Ready(ctx context.Context, template string) error {
	if err := checkTemplate(template); err != nil {
		return err
	}
	if err := d.Have(ctx, template); err != nil {
		return err
	}
	d.mu.Lock()
	d.holderID = "" // asked again: it may have been removed since
	d.mu.Unlock()
	if _, err := d.holder(ctx); err != nil {
		if !notFound(err, "image", HolderImage()) {
			return err
		}
		if HolderRef != "" {
			if _, err := d.run(ctx, "pull", "--quiet", HolderRef); err != nil {
				return fmt.Errorf("the firewall holder's image %s can't be had: %w", HolderRef, err)
			}
		} else {
			var out bytes.Buffer
			errOut := &tail{max: 4096}
			if err := d.o.Docker.Run(ctx, []string{"build", "--quiet", "--label", LabelImage + "=holder",
				"--tag", HolderImage(), "-"}, nil, strings.NewReader(holderDockerfile), &out, errOut); err != nil {
				return fmt.Errorf("the firewall holder's image can't be built: %v: %s", err, strings.TrimSpace(errOut.String()))
			}
		}
		if _, err := d.holder(ctx); err != nil {
			return err
		}
	}
	return d.room(ctx)
}

// room is the full disk of section 6: no container is made when the disk
// Docker keeps them on has less than MinFree left.
func (d *Docker) room(ctx context.Context) error {
	if d.o.MinFree == 0 {
		return nil
	}
	free := d.o.Free
	if free == nil {
		free = d.free
	}
	n, err := free(ctx)
	if err != nil {
		return &env.NotReady{Key: "disk", Cause: "Docker doesn't say how full its disk is: " + err.Error(),
			Remedy: "burner doctor checks Docker; its jobs wait meanwhile"}
	}
	if n < d.o.MinFree {
		return &env.NotReady{Key: "disk", Cause: fmt.Sprintf("Docker's disk has %s left, and a job's container needs %s",
			disk.Words(n), disk.Words(d.o.MinFree)),
			Remedy: "free some room on it (docker system df says what takes it; docker image prune and docker builder prune " +
				"give it back), or lower disk.containers in config.toml; its jobs wait meanwhile"}
	}
	return nil
}

// free asks how much room the disk containers are written to has left. That
// disk is the daemon's, which on a Mac is inside Docker's own VM: so it is
// asked from inside a container, the holder's image with no network, which
// reads its own root's file system and is removed as it ends.
func (d *Docker) free(ctx context.Context) (uint64, error) {
	id, err := d.holder(ctx)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := d.run(ctx, "run", "--rm", "--network", "none", "--label", LabelRole+"=probe", "--entrypoint", "df", id, "-Pk", "/")
	if err != nil {
		return 0, err
	}
	// Filesystem 1024-blocks Used Available Capacity Mounted on
	lines := strings.Split(strings.TrimSpace(out), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	if len(lines) < 2 || len(fields) < 6 {
		return 0, fmt.Errorf("df in a container answered %q", printable(out))
	}
	kb, err := strconv.ParseUint(fields[3], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("df in a container answered %q", printable(out))
	}
	return kb * 1024, nil
}

// holder finds the holder image and remembers its ID: the holder runs by that
// ID, never by its tag, which anything can move.
func (d *Docker) holder(ctx context.Context) (string, error) {
	d.mu.Lock()
	id := d.holderID
	d.mu.Unlock()
	if id != "" {
		return id, nil
	}
	out, err := d.run(ctx, "image", "inspect", "--format", `{{.Id}}|{{index .Config.Labels "`+LabelImage+`"}}`, HolderImage())
	if err != nil {
		return "", err
	}
	id, label, _ := strings.Cut(out, "|")
	if !strings.HasPrefix(id, "sha256:") || !idRE.MatchString(strings.TrimPrefix(id, "sha256:")) || label != "holder" {
		return "", fmt.Errorf("the image %s isn't burner's holder (%q)", HolderImage(), out)
	}
	d.mu.Lock()
	d.holderID = id
	d.mu.Unlock()
	return id, nil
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
	if notFound(err, kind, name) {
		return object{}, false, nil
	}
	if err != nil {
		return object{}, false, err
	}
	id, label, ok := strings.Cut(out, "|")
	if !ok || !idRE.MatchString(id) {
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
	if !validHandle(handle) {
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
	cpus, memory := d.Limits(ctx)
	if !validHandle(handle) {
		return "", fmt.Errorf("invalid handle %q", handle)
	}
	if err := checkTemplate(template); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			if derr := d.Destroy(cctx, handle, ""); derr != nil {
				err = errors.Join(err, fmt.Errorf("and cleaning up after it: %w", derr))
			} else if found, ferr := d.Find(cctx, handle); ferr == nil && !found {
				err = fmt.Errorf("%w (%w)", err, env.ErrNothingMade)
			}
		}
	}()
	args := append([]string{"network", "create", "--driver", "bridge",
		"--opt", "com.docker.network.bridge.enable_icc=false"}, d.labels(handle, "network")...)
	if _, err := d.run(ctx, append(args, "--", handle)...); err != nil {
		return "", err
	}
	holderImage, err := d.holder(ctx)
	if err != nil {
		return "", fmt.Errorf("the firewall holder's image: %w", err)
	}
	holder := holderName(handle)
	args = append([]string{"run", "--detach", "--name", holder, "--network", handle, "--restart", "no",
		"--pull", "never", "--cap-add", "NET_ADMIN", "--memory", "64m", "--pids-limit", "64"}, d.labels(handle, "holder")...)
	if !d.o.noIPv6Sysctl {
		args = append(args, "--sysctl", "net.ipv6.conf.all.disable_ipv6=1")
	}
	host, err := d.hostPublic()
	if err != nil {
		return "", fmt.Errorf("listing the host's addresses: %w", err)
	}
	script := d.o.HolderScript
	if script == "" {
		script = RuleScript(host...)
	}
	args = append(args, "--entrypoint", "sh", holderImage, "-c", script)
	if _, err := d.run(ctx, args...); err != nil {
		return "", fmt.Errorf("starting the firewall holder: %w", err)
	}
	if err := d.waitRule(ctx, holder, host); err != nil {
		return "", err
	}
	// The job: in the holder's namespace, without the capabilities to change it
	// (NET_ADMIN is not given; NET_RAW is taken away), nothing of the host.
	args = append([]string{"create", "--name", handle, "--network", "container:" + holder,
		"--cap-drop", "NET_RAW", "--cap-drop", "NET_ADMIN", "--restart", "no",
		"--memory", memory, "--cpus", cpus, "--pids-limit", fmt.Sprint(d.o.PidsLimit)},
		d.labels(handle, "job")...)
	// PID 1 is a shell that waits: it reaps what the job leaves behind, and,
	// being PID 1, outlives the kill that ends a cancelled command.
	args = append(args, "--user", d.o.User, "--pull", "never", "--entrypoint", "sh", template, "-c", pid1)
	id, err = d.run(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("creating the job's container: %w", err)
	}
	if !idRE.MatchString(id) {
		return "", fmt.Errorf("creating the job's container: Docker answered %q, not an ID", id)
	}
	return id, nil
}

// No TERM trap: PID 1 without a handler ignores the signals sent to it from
// inside, so the job can't stop it; burner removes an instance with SIGKILL.
//
// A SIGTERM to it (Docker stopping the container: docker stop, a daemon
// shutting down with the machine) is passed on as SIGINT to every other
// process, the runner's among them, which ends its job and tells GitHub (its
// own sleep, which ignores SIGINT as a background job, gets SIGTERM); it
// waits for them 9 seconds at most, within Docker's 10, then ends. Docker
// stops the containers as the machine shuts down, when burner can no longer
// ask it to run anything (seen on Ubuntu 26.04, 2026-11-30: the daemon is
// stopped in the same tenth of a second as the user's services).
const pid1 = `trap 'kill -TERM $! 2>/dev/null
kill -INT -1 2>/dev/null
i=0
while [ "$i" -lt 45 ]; do
	n=0
	for p in /proc/[0-9]*; do
		st=
		while read -r k v rest; do
			if [ "$k" = State: ]; then st=$v; break; fi
		done < "$p/status" 2>/dev/null
		[ -n "$st" ] && [ "$st" != Z ] && n=$((n+1))
	done
	[ "$n" -le 1 ] && exit 0
	sleep 0.2
	i=$((i+1))
done
exit 0' TERM
while :; do sleep 2147483647 & wait $!; done`

// waitRule waits until the holder says its rule is in place, and checks it.
func (d *Docker) waitRule(ctx context.Context, holder string, host []string) error {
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
	// Read back whole: the rule, exactly, and IPv6 off. A rule that also
	// accepts what it should refuse reads differently.
	rules, err := d.run(ctx, "exec", holder, "iptables", "-w", "-S")
	if err != nil {
		return fmt.Errorf("reading the network rule back: %w", err)
	}
	if rules != strings.TrimSpace(ruleListing(host...)) {
		return fmt.Errorf("the network rule in place isn't burner's, so the job doesn't start:\n%s", rules)
	}
	v6, err := d.run(ctx, "exec", holder, "cat", "/proc/sys/net/ipv6/conf/all/disable_ipv6")
	if err != nil {
		return fmt.Errorf("reading IPv6's setting back: %w", err)
	}
	if v6 != "1" {
		return errors.New("IPv6 is on in the instance, and the rule doesn't cover it, so the job doesn't start")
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

// The wrapper an Exec's command runs under: it writes the command's own exit
// code where Exec then reads it. No code written means the command's outcome
// isn't known, whatever docker exec's own exit code says.
const wrapper = `("$@"); c=$?; echo $c > "$BURNER_EXIT_FILE"; exit $c`

// The exit code an Exec returns is what the command reports, trusted no more
// than the job is: it could exit with any code, or write any to the file. A
// command can also leave processes behind after it ends, which is why an
// instance is destroyed after its job, whatever Exec said.

// Exec runs a command in the job's container. Its environment goes to the
// docker process's own environment and is named, not given, on docker's
// command line. stderr reaches out with stdout. A cancelled Exec kills every
// process of the instance but its PID 1: an instance runs one job.
func (d *Docker) Exec(ctx context.Context, handle string, c env.Command, out io.Writer) (int, error) {
	if len(c.Args) == 0 {
		return -1, errors.New("no command")
	}
	// Whatever stops the command from running is the instance's failure.
	o, ok, err := d.inspect(ctx, "container", handle)
	if err != nil {
		return -1, fmt.Errorf("%w: %w", env.ErrNoExitCode, err)
	}
	if !ok {
		return -1, fmt.Errorf("no instance %s: %w", handle, env.ErrNoExitCode)
	}
	if err := ours(o, "container", handle, handle); err != nil {
		return -1, fmt.Errorf("%w: %w", env.ErrNoExitCode, err)
	}
	state, err := d.run(ctx, "container", "inspect", "--format", "{{.State.Status}}", o.id)
	if err != nil {
		return -1, fmt.Errorf("%w: %w", env.ErrNoExitCode, err)
	}
	if state != "running" {
		return -1, fmt.Errorf("instance %s is %s: %w", handle, state, env.ErrNoExitCode)
	}
	b := make([]byte, 8)
	rand.Read(b)
	exitFile := "/tmp/.burner-exit-" + hex.EncodeToString(b)
	user := c.User
	if user == "" {
		user = d.o.User
	}
	args := []string{"exec", "--user", user}
	if c.Stdin != nil {
		args = append(args, "--interactive")
	}
	if c.Dir != "" {
		args = append(args, "--workdir", c.Dir)
	}
	args = append(args, "--env", "BURNER_EXIT_FILE="+exitFile)
	var extra []string
	keys := make([]string, 0, len(c.Env))
	for k := range c.Env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if !envNameRE.MatchString(k) || reservedEnv(k) || k == "BURNER_EXIT_FILE" {
			return -1, fmt.Errorf("the environment name %q can't be given to a command", k)
		}
		args = append(args, "--env", k)
		extra = append(extra, k+"="+c.Env[k])
	}
	args = append(args, o.id, "sh", "-c", wrapper, "burner-exec")
	args = append(args, c.Args...)
	errTail := &tail{max: 4096}
	// stdout and stderr are copied by two goroutines: one lock keeps their
	// writes to out whole and in turn.
	w := &lockedWriter{w: out}
	runErr := d.o.Docker.Run(ctx, args, extra, c.Stdin, w, io.MultiWriter(w, errTail))
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		// Stopping docker exec doesn't stop the command. The container is
		// stopped: its PID 1 passes the SIGTERM on as SIGINT, and the runner
		// ends its job and tells GitHub; a runner killed at once can't, and
		// GitHub fails its job only when it misses the runner, ten minutes
		// later, holding its registration until then (seen on 2026-11-30).
		// What still runs after StopGrace Docker kills.
		d.askToStop(after, o.id)
		if st, _ := d.run(after, "container", "inspect", "--format", "{{.State.Status}}", o.id); st != "running" {
			return -1, ctx.Err()
		}
		if _, err := d.run(after, "exec", "--user", "0", o.id, "sh", "-c", "kill -KILL -1 2>/dev/null; true"); err != nil {
			return -1, errors.Join(ctx.Err(), fmt.Errorf("stopping the command: %w", err))
		}
		return -1, ctx.Err()
	}
	// The file is the command's own, as its exit code is: a job can write any
	// code there, as it could exit with any. What it can't do is make this
	// read run long or large: a few bytes, whatever the file is.
	code, err := d.run(after, "exec", "--user", "0", o.id, "sh", "-c", `[ -f "$1" ] && [ ! -L "$1" ] && head -c 8 -- "$1"; rm -f -- "$1"`, "burner-exit", exitFile)
	n, perr := strconv.Atoi(code)
	if err != nil || perr != nil || n < 0 || n > 255 {
		return -1, fmt.Errorf("%w: docker exec: %v: %s", env.ErrNoExitCode, runErr, printable(strings.TrimSpace(errTail.String())))
	}
	return n, nil
}

// askToStop stops the container (docker stop): its PID 1 passes the SIGTERM
// on to the job's processes as SIGINT, and Docker kills what still runs after
// StopGrace. A container that isn't running, or doesn't answer, is left to
// what comes next.
func (d *Docker) askToStop(ctx context.Context, id string) {
	grace := d.o.StopGrace
	if grace <= 0 {
		grace = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, grace+10*time.Second)
	defer cancel()
	d.run(ctx, "stop", "--time", strconv.Itoa(int(grace/time.Second)), id)
}

// Destroy removes the job's container, the holder and the network, each found
// by its exact name, checked to be this instance's, and removed by its ID.
func (d *Docker) Destroy(ctx context.Context, handle, instanceID string) error {
	if !validHandle(handle) {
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
			if p.name == handle {
				// A runner still running (its burner was killed) is asked
				// to stop first, so it tells GitHub its job ended.
				d.askToStop(ctx, o.id)
			}
			_, err = d.run(ctx, "rm", "--force", "--volumes", o.id)
		} else {
			_, err = d.run(ctx, "network", "rm", o.id)
		}
		if err != nil && !notFound(err, p.kind, o.id) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// printable keeps a job's text from carrying control sequences into an error
// that reaches a log or a terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f && !(r >= 0x80 && r < 0xa0)) {
			return r
		}
		return -1
	}, s)
}

func interfaceAddrs() ([]net.IP, error) {
	as, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []net.IP
	for _, a := range as {
		if n, ok := a.(*net.IPNet); ok {
			out = append(out, n.IP)
		}
	}
	return out, nil
}

// hostPublic is the host's own IPv4 addresses that no range of the rule
// covers, as /32s, sorted. IPv6 is off in an instance.
func (d *Docker) hostPublic() ([]string, error) {
	ips, err := d.o.HostAddrs()
	if err != nil {
		return nil, err
	}
	var nets []*net.IPNet
	for _, b := range blocked {
		_, n, _ := net.ParseCIDR(b)
		nets = append(nets, n)
	}
	seen := map[string]bool{}
	var out []string
	for _, ip := range ips {
		v4 := ip.To4()
		if v4 == nil || slices.ContainsFunc(nets, func(n *net.IPNet) bool { return n.Contains(v4) }) {
			continue
		}
		if s := v4.String() + "/32"; !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out, nil
}
