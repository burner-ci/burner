package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/config"
	"github.com/burner-ci/burner/internal/ledger"
	"github.com/burner-ci/burner/internal/logbook"
	"github.com/burner-ci/burner/internal/service"
)

// Host is what up and down need, and what status, logs and doctor say of the
// service.
type Host struct {
	// Manager is the system's service manager; nil where burner knows none.
	Manager service.Manager
	// StateDir is this burner's state folder: a service installed for
	// another isn't this burner's to change or report on.
	StateDir string
	// Spec is what up installs: this binary, burner run.
	Spec func() (service.Spec, error)
	// Self is this binary's SHA-256; ConfigSum the config's now.
	Self      func() string
	ConfigSum func() string
	// Ready checks what burner needs before up installs it: a repo served,
	// a token.
	Ready func(ctx context.Context) error
	// ErrFile is where the system writes burner's standard error, if a file.
	ErrFile string
	// Poll is how often up and down look again; zero is a second.
	Poll time.Duration
	// AnswerWait is how long up and down wait for a service's burner that
	// runs and doesn't answer; zero is a minute.
	AnswerWait time.Duration
	// StopTotal is the longest burner takes to stop under a service manager.
	StopTotal func(service string) time.Duration
	// Forget removes what burner registered with GitHub for this machine (its
	// scale sets), once no burner runs here: of every repository served, or of
	// only that one. Each line says what came of one scale set, and whether
	// GitHub confirmed it gone.
	Forget func(ctx context.Context, only *config.Repo) ([]string, error)
	// Kept says what down leaves on this machine as a cache, each with its
	// size and the command that removes it.
	Kept func(ctx context.Context) []string
}

func (h Host) poll() time.Duration {
	if h.Poll > 0 {
		return h.Poll
	}
	return time.Second
}

func up(ctx context.Context, args []string, d Deps) error {
	if len(args) > 0 {
		return &usageError{"up takes no arguments"}
	}
	h := d.Host
	m := h.Manager
	if m == nil {
		return errors.New("burner knows no service manager here (launchd on macOS, systemd on Linux): use burner run")
	}
	if other, ok := otherService(d); ok {
		return errOther(m, other, h.StateDir)
	}
	sp, err := h.Spec()
	if err != nil {
		return err
	}
	if err := h.Ready(ctx); err != nil {
		return fmt.Errorf("not installed: %w", err)
	}
	content := m.Render(sp)
	cur, _ := os.ReadFile(m.File())
	s, aerr := serviceStatus(ctx, d)
	switch {
	case aerr == nil && s.Service == "":
		return fmt.Errorf("burner runs in the foreground here (process %d): stop it first (Ctrl-C), then burner up", s.PID)
	case aerr == nil:
		var changes []string
		if s.BinarySum != h.Self() {
			changes = append(changes, "a new binary")
		}
		if s.ConfigSum != h.ConfigSum() {
			changes = append(changes, "a changed config")
		}
		if !bytes.Equal(cur, content) {
			changes = append(changes, "a changed service file")
		}
		if len(changes) == 0 {
			fmt.Fprintf(d.Stdout, "burner is up already: process %d, under %s. Nothing changed.\n", s.PID, m.Name())
			return nil
		}
		what := strings.Join(changes, " and ")
		if err := d.Service.Client.Stop(ctx, api.StopIdle); errors.Is(err, api.ErrBusy) {
			return fmt.Errorf("%s, and a job is under way (%s): nothing is changed now. Run burner up again once it ends "+
				"(burner status shows it), or burner down --wait to stop burner after it", what,
				strings.TrimPrefix(err.Error(), api.ErrBusy.Error()+": "))
		} else if err != nil {
			return err
		}
		fmt.Fprintf(d.Stdout, "No job under way: burner restarts for %s. It takes no new job from now; if this is "+
			"interrupted, it stays stopped until burner up again.\n", what)
		last := ""
		if err := waitStopped(ctx, d, s.PID, func(s api.Status) {
			// A waiting runner that took its job as it was given up: it
			// runs to its end first.
			for _, a := range s.Attempts {
				if a.Phase == ledger.PhaseRunning && !a.Settling && a.Handle != last {
					last = a.Handle
					fmt.Fprintf(d.Stdout, "  a runner took a job as burner stopped (%s): the restart waits for it.\n", a.Repo)
				}
			}
		}); err != nil {
			return fmt.Errorf("%w: burner takes no new job and stops after what is under way; run burner up again", err)
		}
	case !errors.Is(aerr, api.ErrNotRunning):
		return aerr
	}
	if err := m.Install(ctx, content); err != nil {
		return fmt.Errorf("%w (burner isn't running: run burner up again once that is fixed)", err)
	}
	s, err = waitAnswer(ctx, d)
	if err != nil {
		return fmt.Errorf("installed, and burner doesn't answer: %w (burner logs and burner status say more)", err)
	}
	fmt.Fprintf(d.Stdout, "burner is up: process %d, as %s.\n", s.PID, m.Notes())
	fmt.Fprintf(d.Stdout, "Its file: %s (it holds no token).\n", m.File())
	return nil
}

// serviceStatus is the running burner's status, with what the service
// manager says checked against it: a service whose process runs and doesn't
// answer here (starting, or with another state directory than this shell's)
// is waited for, up to a minute, then refused, never taken for none; a burner
// that answers and isn't the service's process is refused.
func serviceStatus(ctx context.Context, d Deps) (api.Status, error) {
	wait := d.Host.AnswerWait
	if wait == 0 {
		wait = time.Minute
	}
	deadline := time.Now().Add(wait)
	for {
		s, err := d.Service.Client.Status(ctx)
		st, serr := d.Host.Manager.State(ctx)
		if serr != nil {
			return s, serr
		}
		switch {
		case err == nil && s.Service != "" && st.Running && s.PID != st.PID:
			return s, fmt.Errorf("the burner answering here (process %d) isn't the service's (process %d): "+
				"they use other state directories? nothing is changed", s.PID, st.PID)
		case err == nil || !errors.Is(err, api.ErrNotRunning) || !st.Running:
			return s, err
		}
		if time.Now().After(deadline) {
			return s, fmt.Errorf("the service's burner (process %d) runs and doesn't answer on its socket here "+
				"(another state directory than this shell's XDG_STATE_HOME?): burner can't tell whether a job is under "+
				"way, and changes nothing", st.PID)
		}
		select {
		case <-ctx.Done():
			return s, ctx.Err()
		case <-time.After(d.Host.poll()):
		}
	}
}

// waitAnswer waits until the service's burner answers, up to a minute: it
// answers from its first seconds, before it is ready to serve.
func waitAnswer(ctx context.Context, d Deps) (api.Status, error) {
	deadline := time.Now().Add(time.Minute)
	for {
		s, err := d.Service.Client.Status(ctx)
		if err == nil && s.Service != "" {
			return s, nil
		}
		if time.Now().After(deadline) {
			if err == nil {
				err = errors.New("a burner answers, not the service's")
			}
			if st, serr := d.Host.Manager.State(ctx); serr == nil {
				err = fmt.Errorf("%w; the service: %s", err, st.Detail)
			}
			return api.Status{}, err
		}
		select {
		case <-ctx.Done():
			return api.Status{}, ctx.Err()
		case <-time.After(d.Host.poll()):
		}
	}
}

// waitStopped waits for the burner of process pid to end, saying now and
// then what is under way (said is called each time, for down --wait).
func waitStopped(ctx context.Context, d Deps, pid int, said func(api.Status)) error {
	for {
		s, err := d.Service.Client.Status(ctx)
		if errors.Is(err, api.ErrNotRunning) || (err == nil && s.PID != pid) || !service.Alive(pid) {
			// The socket goes before the process: wait for that too.
			for service.Alive(pid) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(d.Host.poll()):
				}
			}
			return nil
		}
		if err == nil && said != nil {
			said(s)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.Host.poll()):
		}
	}
}

func down(ctx context.Context, args []string, d Deps) error {
	wait := false
	switch {
	case len(args) == 1 && args[0] == "--wait":
		wait = true
	case len(args) > 0:
		return &usageError{"down takes only --wait"}
	}
	m := d.Host.Manager
	if m == nil {
		return errors.New("burner knows no service manager here (launchd on macOS, systemd on Linux)")
	}
	if other, ok := otherService(d); ok {
		// This burner isn't that service: the service is left alone. What
		// this burner registered with GitHub (a foreground run's scale sets)
		// goes, once it doesn't run.
		if s, err := d.Service.Client.Status(ctx); err == nil {
			return fmt.Errorf("burner runs in the foreground here (process %d): Ctrl-C stops it; burner down then removes its scale sets", s.PID)
		} else if !errors.Is(err, api.ErrNotRunning) {
			return err
		}
		fmt.Fprintf(d.Stdout, "%s %s is installed for another state folder (%s), not this burner's: it is left alone.\n",
			m.Name(), m.Label(), other)
		forget(ctx, d)
		fmt.Fprintln(d.Stdout, "The images are the installed service's too: keep them while it serves.")
		printLedger(d)
		return nil
	}
	s, aerr := serviceStatus(ctx, d)
	if aerr != nil && !errors.Is(aerr, api.ErrNotRunning) && wait {
		// Without an answer, burner can't be asked to let its jobs finish:
		// stopping it would end them.
		return fmt.Errorf("%w: nothing is stopped (burner down without --wait stops it, ending its jobs)", aerr)
	}
	st, err := m.State(ctx)
	if err != nil {
		return err
	}
	running := aerr == nil
	if running && s.Service == "" {
		return fmt.Errorf("burner runs in the foreground here (process %d), not as the service: Ctrl-C stops it", s.PID)
	}
	if !st.Installed && !st.Loaded {
		if aerr != nil && !errors.Is(aerr, api.ErrNotRunning) {
			// A burner may run here and not answer this one: what it
			// registered with GitHub stays.
			return fmt.Errorf("no service is installed, and %w", aerr)
		}
		fmt.Fprintln(d.Stdout, "No service of burner's is installed here: nothing to stop.")
		// What a failed up or down left (lingering it turned on) goes too.
		if err := m.Remove(ctx); err != nil {
			return err
		}
		forget(ctx, d)
		return nil
	}
	if wait && running {
		if err := d.Service.Client.Stop(ctx, api.StopWait); err != nil {
			return err
		}
		fmt.Fprintln(d.Stdout, "burner takes no new job, and stops once the jobs under way end. Waiting for them "+
			"(Ctrl-C stops waiting; burner still stops after them, and the service stays installed).")
		last := ""
		err := waitStopped(ctx, d, s.PID, func(s api.Status) {
			var under []string
			for _, a := range s.Attempts {
				under = append(under, a.Repo+" ("+string(a.Phase)+")")
			}
			now := strings.Join(under, ", ")
			if now != last {
				last = now
				if now == "" {
					now = "nothing"
				}
				fmt.Fprintf(d.Stdout, "  under way: %s\n", now)
			}
		})
		if err != nil {
			return err
		}
		fmt.Fprintln(d.Stdout, "The jobs under way ended, and burner stopped.")
	} else if running {
		under := 0
		for _, a := range s.Attempts {
			if !a.Settling {
				under++
			}
		}
		limit := "a few minutes"
		if d.Host.StopTotal != nil {
			limit = d.Host.StopTotal(s.Service).String()
		}
		fmt.Fprintf(d.Stdout, "Stopping burner (process %d): %d attempts under way end, their instances and runners "+
			"removed (up to %s; what isn't done by then stays owed in the ledger).\n", s.PID, under, limit)
	}
	if err := m.Remove(ctx); err != nil {
		return err
	}
	fmt.Fprintf(d.Stdout, "burner is down: %s %s removed.\n", m.Name(), m.Label())
	forget(ctx, d)
	printLedger(d)
	return nil
}

// printLedger says what the ledger still owes, or that it owes nothing.
func printLedger(d Deps) {
	attempts, _, lerr := d.Service.Ledger()
	switch {
	case lerr != nil:
		fmt.Fprintf(d.Stdout, "The ledger: %v\n", lerr)
	case len(attempts) == 0:
		fmt.Fprintln(d.Stdout, "The ledger holds nothing: nothing of burner's is left to clean up.")
	default:
		printAttempts(d.Stdout, attempts, "Still owed in the ledger (settled when burner next starts):")
	}
}

// forget removes what burner registered with GitHub for this machine: with
// no burner running, nothing listens on it. It then says what down keeps on
// this machine, and how to remove it.
func forget(ctx context.Context, d Deps) {
	if d.Host.Forget != nil {
		lines, err := d.Host.Forget(ctx, nil)
		for _, l := range lines {
			fmt.Fprintln(d.Stdout, l)
		}
		if err != nil {
			fmt.Fprintf(d.Stdout, "Not removed from GitHub: %v (burner down tries again).\n", err)
		}
	}
	if d.Host.Kept == nil {
		return
	}
	if kept := d.Host.Kept(ctx); len(kept) > 0 {
		fmt.Fprintln(d.Stdout, "Kept on this machine, so the next burner up doesn't fetch them again:")
		for _, k := range kept {
			fmt.Fprintf(d.Stdout, "  %s\n", k)
		}
	}
}

// serviceCheck is what status, logs and doctor say of the service; s is the
// running burner's status, nil when none answers.
func serviceCheck(ctx context.Context, d Deps, s *api.Status) api.Check {
	m := d.Host.Manager
	c := api.Check{Name: "service"}
	if m == nil {
		c.OK, c.Detail = true, "no service manager burner knows here: burner run only"
		return c
	}
	if other, ok := otherService(d); ok {
		c.OK = true
		c.Detail = fmt.Sprintf("%s %s is installed for another state folder (%s), not this burner's (%s): it isn't this one's to "+
			"start or stop; this one runs in the foreground (burner run)", m.Name(), m.Label(), other, d.Host.StateDir)
		if s != nil {
			c.Detail = fmt.Sprintf("burner runs in the foreground (process %d); ", s.PID) + c.Detail
		}
		return c
	}
	st, err := m.State(ctx)
	switch {
	case err != nil:
		c.Detail = fmt.Sprintf("%s: %v", m.Name(), err)
	case s != nil && s.Service != "":
		c.OK = true
		c.Detail = fmt.Sprintf("%s %s: burner runs, process %d (%s)", m.Name(), m.Label(), s.PID, m.File())
	case s != nil:
		c.OK = true
		c.Detail = fmt.Sprintf("burner runs in the foreground (process %d)", s.PID)
		if st.Installed || st.Loaded {
			c.Detail += fmt.Sprintf("; %s %s is installed too (%s)", m.Name(), m.Label(), st.Detail)
		}
	case !st.Installed && !st.Loaded:
		c.OK = true
		c.Detail = "not installed: burner up installs it; burner run runs burner in the foreground"
	case st.Restarting:
		c.Detail = fmt.Sprintf("%s %s: burner ended (killed, or an error), and %s starts it again shortly (%s); "+
			"burner logs says why it ended", m.Name(), m.Label(), m.Name(), st.Detail)
		if words := lastWords(d.Host.ErrFile, 5); words != "" {
			c.Detail += "; its last words on standard error: " + words
		}
	case st.Running:
		c.OK = true
		c.Detail = fmt.Sprintf("%s %s: process %d is starting, and doesn't answer yet (%s)", m.Name(), m.Label(), st.PID, st.Detail)
	default:
		c.Detail = fmt.Sprintf("%s %s is installed, and burner isn't running (%s): burner logs says why it stopped; "+
			"burner up starts it", m.Name(), m.Label(), st.Detail)
		if words := lastWords(d.Host.ErrFile, 5); words != "" {
			c.Detail += "; its last words on standard error: " + words
		}
	}
	return c
}

// binaryCheck: the burner running is another binary than this one, or read
// another config.
func binaryCheck(d Deps, s api.Status) (api.Check, bool) {
	var w []string
	if s.BinarySum != "" && d.Host.Self != nil && s.BinarySum != d.Host.Self() {
		v := s.Version
		if v == "" {
			v = "unknown"
		}
		w = append(w, fmt.Sprintf("it runs another binary than this one (version %s, from %s; this is %s)", v, s.Binary, d.Version))
	}
	if s.ConfigSum != "" && d.Host.ConfigSum != nil && s.ConfigSum != d.Host.ConfigSum() {
		w = append(w, "the config changed since it started")
	}
	if len(w) == 0 {
		return api.Check{Name: "binary", OK: true, Detail: "the one running is this one, with the config as it is"}, false
	}
	return api.Check{Name: "binary", Detail: strings.Join(w, "; ") +
		": burner up restarts it when no job is under way"}, true
}

// lastWords is the last lines of a small file, on one line.
func lastWords(path string, n int) string {
	if path == "" {
		return ""
	}
	lines, err := logbook.Tail(path, n)
	if err != nil || len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, " / ")
}

func printService(ctx context.Context, w io.Writer, d Deps) {
	c := serviceCheck(ctx, d, nil)
	fmt.Fprintf(w, "The service: %s.\n", c.Detail)
}

// otherService is the state folder of a service installed here for another
// burner than this one (another state folder), and whether there is one.
func otherService(d Deps) (string, bool) {
	m := d.Host.Manager
	if m == nil || d.Host.StateDir == "" {
		return "", false
	}
	content, err := os.ReadFile(m.File())
	if errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	if err != nil {
		// A file burner can't read may be another burner's: left alone.
		return fmt.Sprintf("unknown: %s can't be read", m.File()), true
	}
	served := service.ServedState(content)
	if served == "" {
		// A unit written before it named its folder, with no XDG_STATE_HOME:
		// the default one.
		home, err := os.UserHomeDir()
		if err != nil {
			return "unknown: no home folder", true
		}
		served = filepath.Join(home, ".local", "state", "burner")
	}
	if filepath.Clean(served) == filepath.Clean(d.Host.StateDir) {
		return "", false
	}
	return served, true
}

func errOther(m service.Manager, other, mine string) error {
	return fmt.Errorf("%s %s is installed for another state folder (%s), and this burner's is %s: nothing is changed. That "+
		"service is changed by a burner with its folder (the shell's XDG_STATE_HOME as it was at its burner up); this one "+
		"runs in the foreground: burner run", m.Name(), m.Label(), other, mine)
}
