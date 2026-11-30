// Package vmpaltest is a VMPal in memory, for tests: it answers the vmpal
// commands burner runs, and notes what burner must never give it.
package vmpaltest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// VM is one VM of the fake VMPal.
type VM struct {
	ID, Name, State, Guest, Location string
	AgentControl                     bool
	Tools, Latest                    string
	Shared                           []string
	Forwards                         []int
	LocalNetwork                     string
	Clipboard                        bool
	Files                            map[string]string
	Unpacked                         map[string]bool
	// Protected: not burner's clone (a template, the user's own VM): any
	// command that starts, changes, runs in or deletes it is noted.
	Protected bool
	// Running counts the commands of VMPal's running in it. Orphan: the
	// runner's listener runs with no command around it (VMPal ended the
	// command; the runner, started apart, lives on). Interrupted: the
	// listener was sent its interrupt, which it gets once.
	Running     int
	Orphan      bool
	Interrupted bool
	ends        []context.CancelFunc // end the vmpal commands running for it
	gone        chan struct{}        // closed when it is deleted
}

// call is one vmpal command the fake was given.
type Call struct {
	Args  []string
	Env   []string
	Stdin string
}

// Fake is VMPal, in memory. It takes a VM by its whole ID only, where the
// real one also takes a name or the start of an ID: a command burner gives
// anything else is noted in bad, and fails.
type Fake struct {
	T  *testing.T
	Mu sync.Mutex

	VMs   []*VM
	Calls []Call
	Bad   []string

	ListErr     bool
	CloneErr    string // clone fails with this, having made nothing
	CloneLost   bool   // clone makes the VM and fails
	StartErr    string
	DeleteFails bool // delete says yes and deletes nothing
	// CloneReply and ToolReply, when set, are what clone and the tool call
	// answer instead of their own words (the clone is made all the same).
	CloneReply, ToolReply string
	// command is what a command in a VM does: its output and exit status.
	Command func(ctx context.Context, m *VM, admin bool, cwd string, env []string, stdin string, args []string, out io.Writer) int
	OnStop  func(m *VM)
	Stops   []string // IDs asked to stop their runner
}

var idRE = regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}$`)

// NewID is a VM ID as VMPal makes them.
func NewID() string {
	b := make([]byte, 16)
	rand.Read(b)
	h := strings.ToUpper(hex.EncodeToString(b))
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func New(t *testing.T) *Fake {
	return &Fake{T: t}
}

// add puts a VM in the fake: a template by default (shut down, tools current).
func (f *Fake) Add(name, guest string, change ...func(*VM)) *VM {
	m := &VM{ID: NewID(), Name: name, State: "stopped", Guest: guest, Location: "/vms", AgentControl: true,
		Tools: "0.42", Latest: "0.42", LocalNetwork: "off", Files: map[string]string{}, Unpacked: map[string]bool{}, gone: make(chan struct{}),
		Protected: true}
	for _, c := range change {
		c(m)
	}
	f.Mu.Lock()
	f.VMs = append(f.VMs, m)
	f.Mu.Unlock()
	return m
}

func (f *Fake) ByID(id string) *VM {
	for _, m := range f.VMs {
		if m.ID == id {
			return m
		}
	}
	return nil
}

func (f *Fake) Names() []string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	var out []string
	for _, m := range f.VMs {
		out = append(out, m.Name)
	}
	return out
}

func (f *Fake) Did(verb string) [][]string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	var out [][]string
	for _, c := range f.Calls {
		if c.Args[0] == verb {
			out = append(out, c.Args)
		}
	}
	return out
}

func (m *VM) listed() map[string]any {
	return map[string]any{"id": m.ID, "name": m.Name, "state": m.State, "guest": m.Guest, "location": m.Location,
		"agentControl": m.AgentControl, "diskUsedGB": 10.0}
}

func (m *VM) info() map[string]any {
	l := m.listed()
	tools := map[string]any{"connected": m.State == "running", "latest": m.Latest, "version": m.Tools}
	if m.Tools == "" {
		tools["version"] = nil
	}
	l["tools"] = tools
	var shared, fwd []map[string]any
	for _, s := range m.Shared {
		shared = append(shared, map[string]any{"name": s, "path": "/host/" + s})
	}
	for _, p := range m.Forwards {
		fwd = append(fwd, map[string]any{"hostPort": p, "guestPort": 80})
	}
	l["settings"] = map[string]any{"sharedFolders": shared, "forwardedPorts": fwd, "vsockForwards": []any{},
		"localNetwork": m.LocalNetwork, "clipboard": m.Clipboard, "dragAndDrop": false, "networkModeInEffect": "shared"}
	return l
}

func (f *Fake) Run(ctx context.Context, args []string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	var in string
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	f.Mu.Lock()
	f.Calls = append(f.Calls, Call{Args: slices.Clone(args), Env: slices.Clone(env), Stdin: in})
	f.Mu.Unlock()
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	fail := func(format string, a ...any) (int, error) {
		fmt.Fprintf(stderr, "vmpal: "+format+"\n", a...)
		return 1, nil
	}
	// the VM a command names: by its whole ID, or it is noted. A VM that
	// isn't burner's clone is only ever looked at, or cloned.
	vmOf := func(ref string) *VM {
		if !idRE.MatchString(ref) {
			f.Bad = append(f.Bad, fmt.Sprintf("%s given %q, not a whole ID", args[0], ref))
			return nil
		}
		m := f.ByID(ref)
		if m != nil && m.Protected && args[0] != "info" && args[0] != "clone" {
			f.Bad = append(f.Bad, fmt.Sprintf("%s on %q, which isn't burner's clone", args[0], m.Name))
			return nil
		}
		return m
	}
	flag := func(name string) bool { return slices.Contains(args, name) }
	switch args[0] {
	case "list":
		f.Mu.Lock()
		defer f.Mu.Unlock()
		if f.ListErr {
			return fail("VMPal isn't running.")
		}
		var vms []map[string]any
		for _, m := range f.VMs {
			vms = append(vms, m.listed())
		}
		json.NewEncoder(stdout).Encode(map[string]any{"vms": vms})
		return 0, nil
	case "info":
		f.Mu.Lock()
		defer f.Mu.Unlock()
		m := vmOf(args[1])
		if m == nil {
			return fail("There's no VM “%s”. vmpal list lists them.", args[1])
		}
		json.NewEncoder(stdout).Encode(m.info())
		return 0, nil
	case "clone":
		f.Mu.Lock()
		defer f.Mu.Unlock()
		src := vmOf(args[1])
		if src == nil {
			return fail("There's no VM “%s”.", args[1])
		}
		if f.CloneErr != "" {
			return fail("%s", f.CloneErr)
		}
		if src.State != "stopped" {
			return fail("“%s” isn't shut down.", src.Name)
		}
		name := args[slices.Index(args, "--name")+1]
		c := &VM{ID: NewID(), Name: name, State: "stopped", Guest: src.Guest, Location: src.Location, AgentControl: src.AgentControl,
			Tools: src.Tools, Latest: src.Latest, Shared: slices.Clone(src.Shared), Forwards: slices.Clone(src.Forwards),
			LocalNetwork: src.LocalNetwork, Clipboard: src.Clipboard, Files: map[string]string{}, Unpacked: map[string]bool{},
			gone: make(chan struct{})}
		// A clone holds what its template holds.
		for k, v := range src.Files {
			c.Files[k] = v
		}
		for k, v := range src.Unpacked {
			c.Unpacked[k] = v
		}
		f.VMs = append(f.VMs, c)
		if f.CloneLost {
			return fail("The connection to VMPal was lost.")
		}
		if f.CloneReply != "" {
			fmt.Fprintln(stdout, strings.ReplaceAll(f.CloneReply, "$TEMPLATE", src.ID))
			return 0, nil
		}
		json.NewEncoder(stdout).Encode(c.listed())
		return 0, nil
	case "set":
		f.Mu.Lock()
		defer f.Mu.Unlock()
		m := vmOf(args[1])
		if m == nil {
			return fail("There's no VM “%s”.", args[1])
		}
		for i := 2; i+1 < len(args); i += 2 {
			switch args[i] {
			case "--local-network":
				m.LocalNetwork = args[i+1]
			case "--clipboard":
				m.Clipboard = args[i+1] == "on"
			case "--unshare":
				m.Shared = slices.DeleteFunc(m.Shared, func(s string) bool { return s == args[i+1] })
			case "--unforward":
				m.Forwards = slices.DeleteFunc(m.Forwards, func(p int) bool { return fmt.Sprint(p) == args[i+1] })
			}
		}
		return 0, nil
	case "start":
		f.Mu.Lock()
		defer f.Mu.Unlock()
		m := vmOf(args[1])
		if m == nil {
			return fail("There's no VM “%s”.", args[1])
		}
		if f.StartErr != "" {
			return fail("%s", f.StartErr)
		}
		if m.Guest == "macOS" {
			n := 0
			for _, o := range f.VMs {
				if o.Guest == "macOS" && o.State != "stopped" && o.State != "suspended" {
					n++
				}
			}
			if n >= 2 {
				return fail("Two macOS VMs are running already, as many as macOS allows. Stop or suspend one first.")
			}
		}
		m.State = "running"
		return 0, nil
	case "cp":
		f.Mu.Lock()
		defer f.Mu.Unlock()
		from, to := args[len(args)-2], args[len(args)-1]
		if id, file, ok := strings.Cut(from, ":"); ok && idRE.MatchString(id) {
			// Out of the VM.
			m := vmOf(id)
			if m == nil || m.State != "running" {
				return fail("“%s” isn't running.", id)
			}
			if m.Guest == "macOS" && m.Running > 0 {
				// As the real one: a copy out is a command in the VM.
				return fail("Two CLI commands are already running in this VM. Read or cancel a job before starting another.")
			}
			data, ok := m.Files[file]
			if !ok {
				return fail("There's no “%s” in the VM.", file)
			}
			os.WriteFile(to, []byte(data), 0o600)
			return 0, nil
		}
		id, file, _ := strings.Cut(to, ":")
		m := vmOf(id)
		if m == nil || m.State != "running" {
			return fail("“%s” isn't running.", id)
		}
		if m.Guest == "macOS" && m.Running > 0 {
			return fail("Two CLI commands are already running in this VM. Read or cancel a job before starting another.")
		}
		b, err := os.ReadFile(from)
		if err != nil {
			return fail("%v", err)
		}
		m.Files[file] = string(b)
		return 0, nil
	case "tool":
		if len(args) != 3 || args[1] != "vmpal_exec" || args[2] != "-" {
			f.Bad = append(f.Bad, "tool called otherwise than vmpal_exec -")
			return fail("unknown tool")
		}
		var c struct {
			VM      string            `json:"vm"`
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			Wait    int               `json:"waitSeconds"`
		}
		if err := json.Unmarshal([]byte(in), &c); err != nil {
			return fail("not JSON")
		}
		if c.Wait < 0 || c.Wait > 30 {
			// As the real one answers, with exit status 1.
			fmt.Fprintln(stdout, `{"isError":true,"text":"waitSeconds must be an integer in 0…30."}`)
			return 1, nil
		}
		f.Mu.Lock()
		defer f.Mu.Unlock()
		m := vmOf(c.VM)
		if m == nil || m.State != "running" {
			fmt.Fprintln(stdout, `{"isError":true,"text":"The VM isn't running."}`)
			return 0, nil
		}
		if m.Guest == "macOS" && m.Running > 0 {
			// As the real one: a tool call is a command too.
			fmt.Fprintln(stdout, `{"isError":true,"text":"Two CLI commands are already running in this VM. Read or cancel a job before starting another."}`)
			return 0, nil
		}
		if f.ToolReply != "" {
			fmt.Fprintln(stdout, strings.ReplaceAll(f.ToolReply, "$IN", c.Env["BURNER_IN"]))
			return 1, nil
		}
		if len(c.Args) == 4 && c.Args[2] == "burner-put" {
			m.Files[c.Args[3]] = c.Env["BURNER_IN"]
			fmt.Fprintln(stdout, `{"exitCode":0,"state":"completed","stdout":"","stderr":""}`)
			return 0, nil
		}
		fmt.Fprintln(stdout, `{"exitCode":127,"state":"completed"}`)
		return 0, nil
	case "exec":
		sep := slices.Index(args, "--")
		f.Mu.Lock()
		m := vmOf(args[1])
		if m == nil || m.State != "running" || sep < 0 {
			f.Mu.Unlock()
			fmt.Fprintln(stderr, "vmpal: The VM isn't running.")
			return 125, nil
		}
		cmd := args[sep+1:]
		cwd := ""
		if i := slices.Index(args[:sep], "--cwd"); i >= 0 {
			cwd = args[i+1]
		}
		admin := slices.Contains(args[:sep], "--admin")
		// burner asking whether the runner's listener still runs, and
		// interrupting it if nothing has: refused by a macOS VM that runs
		// its one command.
		if len(cmd) == 6 && cmd[0] == "/bin/sh" && cmd[3] == "burner-stop" {
			defer f.Mu.Unlock()
			switch {
			case m.Guest == "macOS" && m.Running > 0:
				fmt.Fprintln(stderr, "vmpal: Two CLI commands are already running in this VM. Read or cancel a job before starting another.")
				return 125, nil
			case m.Orphan || m.Running > 0:
				// A listener runs: interrupted, if nothing has yet.
				f.interrupt(m)
				if m.Orphan || m.Running > 0 {
					return 3, nil
				}
			}
			return 0, nil
		}
		// Every command comes wrapped: the start of its files' names, an
		// input file or -, the runner's folder, then the command.
		var stdinData string
		if len(cmd) < 8 || cmd[0] != "/bin/sh" || cmd[1] != "-c" || cmd[3] != "burner-exec" {
			f.Bad = append(f.Bad, "a command ran unwrapped: "+strings.Join(cmd[:min(2, len(cmd))], " "))
			f.Mu.Unlock()
			return 125, nil
		}
		if m.Guest == "macOS" && m.Running > 0 {
			// One command at a time in a macOS VM, as the real one.
			f.Mu.Unlock()
			fmt.Fprintln(stderr, "vmpal: Two CLI commands are already running in this VM. Read or cancel a job before starting another.")
			return 125, nil
		}
		if file := cmd[5]; file != "-" {
			data, ok := m.Files[file]
			if !ok {
				f.Mu.Unlock()
				return 125, nil
			}
			delete(m.Files, file)
			stdinData = data
		}
		cmd = cmd[7:]
		// burner's own script that checks and unpacks the runner.
		if len(cmd) == 7 && cmd[0] == "/bin/sh" && cmd[3] == "burner-unpack" {
			defer f.Mu.Unlock()
			file, sum, dir := cmd[4], cmd[5], cmd[6]
			got := sha256.Sum256([]byte(m.Files[file]))
			if hex.EncodeToString(got[:]) != sum {
				fmt.Fprintf(stdout, "the runner copied in has SHA-256 %x, not %s\n", got, sum)
				return 90, nil
			}
			if m.Unpacked[dir] {
				fmt.Fprintf(stdout, "%s exists already in the clone\n", dir)
				return 91, nil
			}
			m.Unpacked[dir] = true
			delete(m.Files, file)
			return 0, nil
		}
		run := f.Command
		if run == nil {
			f.Mu.Unlock()
			return 0, nil
		}
		// The command runs apart from VMPal's own: ending the vmpal command
		// ends VMPal's, and what it ran lives on until it ends by itself or
		// its VM goes.
		m.Running++
		m.Interrupted = false
		cctx, end := context.WithCancel(ctx)
		m.ends = append(m.ends, end)
		life, die := context.WithCancel(context.Background())
		gone := m.gone
		go func() {
			select {
			case <-gone:
				die()
			case <-life.Done():
			}
		}()
		f.Mu.Unlock()
		done := make(chan int, 1)
		ended := false // what the command ran has ended; f.Mu guards it
		go func() {
			code := run(life, m, admin, cwd, env, stdinData, cmd, stdout)
			f.Mu.Lock()
			ended, m.Orphan = true, false
			f.Mu.Unlock()
			die()
			done <- code
		}()
		select {
		case code := <-done:
			f.Mu.Lock()
			m.Running--
			f.Mu.Unlock()
			end()
			return code, nil
		case <-cctx.Done():
			// The vmpal command was ended: VMPal's command goes at once, and
			// the guard interrupts the listener, which lives on.
			f.Mu.Lock()
			m.Running--
			if !ended {
				m.Orphan = true
				f.interrupt(m)
				if ended { // it ended as it was interrupted
					m.Orphan = false
				}
			}
			f.Mu.Unlock()
			return -1, context.Cause(cctx)
		}
	case "delete":
		f.Mu.Lock()
		defer f.Mu.Unlock()
		m := vmOf(args[1])
		if m == nil {
			return fail("There's no VM “%s”. vmpal list lists them.", args[1])
		}
		if !flag("--permanently") {
			f.Bad = append(f.Bad, "delete without --permanently: the clone would go to the Trash")
		}
		if m.State != "stopped" && !flag("--force") {
			return fail("“%s” is running.", m.Name)
		}
		if !f.DeleteFails {
			f.VMs = slices.DeleteFunc(f.VMs, func(o *VM) bool { return o == m })
			close(m.gone)
		}
		fmt.Fprintf(stdout, "Deleted “%s” for good.\n", m.Name)
		return 0, nil
	}
	f.Bad = append(f.Bad, "unknown command "+args[0])
	return 2, nil
}

// interrupt is the runner's listener in m getting its interrupt, once; f.Mu
// is held.
func (f *Fake) interrupt(m *VM) {
	if m.Interrupted {
		return
	}
	m.Interrupted = true
	f.Stops = append(f.Stops, m.ID)
	on := f.OnStop
	f.Mu.Unlock()
	if on != nil {
		on(m)
	}
	f.Mu.Lock()
}

// EndCommands ends the vmpal commands running for a VM, as ending them on
// the host does.
func (f *Fake) EndCommands(id string) {
	f.Mu.Lock()
	var ends []context.CancelFunc
	if m := f.ByID(id); m != nil {
		ends, m.ends = m.ends, nil
	}
	f.Mu.Unlock()
	for _, end := range ends {
		end()
	}
}

// clean fails the test if burner gave vmpal something it must not.
func (f *Fake) Clean() {
	f.T.Helper()
	f.Mu.Lock()
	defer f.Mu.Unlock()
	for _, b := range f.Bad {
		f.T.Errorf("vmpal was misused: %s", b)
	}
}

// everything is all the fake was given, in one text: arguments, environments,
// standard inputs.
func (f *Fake) Everything(stdin bool) string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	var b bytes.Buffer
	for _, c := range f.Calls {
		fmt.Fprintln(&b, strings.Join(c.Args, " "))
		fmt.Fprintln(&b, strings.Join(c.Env, " "))
		if stdin {
			fmt.Fprintln(&b, c.Stdin)
		}
	}
	return b.String()
}
