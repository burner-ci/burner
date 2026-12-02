package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/ledger"
	"github.com/burner-ci/burner/internal/logbook"
)

// Service is what the status, logs, env and doctor commands need: the running
// burner's API, and what they say when none runs.
type Service struct {
	Client *api.Client
	// LogFile is burner's log, read as it was left when none runs.
	LogFile string
	// Ledger reads the ledger, read only, when none runs.
	Ledger func() ([]ledger.Attempt, []ledger.Entry, error)
	// Envs, EnvCheck and Doctor are the local answers.
	Envs     func() ([]api.Env, error)
	EnvCheck func(ctx context.Context) []api.Check
	Doctor   func(ctx context.Context) []api.Check
}

// Tokens is burner's token store.
type Tokens interface {
	Set(ctx context.Context, tok string) error
	Remove(ctx context.Context) error
}

const notRunning = "burner isn't running here."

func status(ctx context.Context, args []string, d Deps) error {
	if len(args) > 0 {
		return &usageError{"status takes no arguments"}
	}
	s, err := d.Service.Client.Status(ctx)
	if errors.Is(err, api.ErrNotRunning) {
		fmt.Fprintln(d.Stdout, notRunning)
		printService(ctx, d.Stdout, d)
		attempts, history, lerr := d.Service.Ledger()
		if lerr != nil {
			fmt.Fprintf(d.Stdout, "The ledger: %v\n", lerr)
			return nil
		}
		printAttempts(d.Stdout, attempts, "What the ledger still holds (settled when burner starts):")
		printHistory(d.Stdout, history)
		return nil
	}
	if err != nil {
		return err
	}
	w := d.Stdout
	how := "in the foreground"
	if s.Service != "" {
		how = "under " + s.Service
	}
	if s.Starting {
		fmt.Fprintf(w, "burner is starting here: process %d %s, since %s, machine %s ('burner logs' shows how far it is).\n",
			s.PID, how, s.Started.Format(time.DateTime), s.Machine)
		if c, bad := binaryCheck(d, s); bad {
			fmt.Fprintf(w, "Note: %s.\n", c.Detail)
		}
		return nil
	}
	fmt.Fprintf(w, "burner runs here: process %d %s, since %s, machine %s.\n", s.PID, how, s.Started.Format(time.DateTime), s.Machine)
	if s.Version != "" {
		sum := s.BinarySum
		if len(sum) > 12 {
			sum = sum[:12]
		}
		fmt.Fprintf(w, "Its build: burner %s, %s (SHA-256 %s…).\n", s.Version, s.Binary, sum)
	}
	if c, bad := binaryCheck(d, s); bad {
		fmt.Fprintf(w, "Note: %s.\n", c.Detail)
	}
	if s.Draining {
		fmt.Fprintln(w, "It takes no new job, and stops once the jobs under way end (burner down --wait, or burner up's restart).")
	}
	if s.Token != "" {
		if s.Token == "gh" {
			fmt.Fprint(w, "GitHub token: gh's (none set with burner token set)")
		} else {
			fmt.Fprintf(w, "GitHub token: the one set with burner token set, from the %s", s.Token)
		}
		if !s.TokenExpires.IsZero() {
			fmt.Fprintf(w, "; it %s", api.ExpiryWords(s.TokenExpires, time.Now()))
		}
		fmt.Fprintln(w, ".")
	}
	r := s.Runner
	fmt.Fprintf(w, "Runner %s (%s).", r.Version, r.Image)
	if !r.Checked.IsZero() {
		fmt.Fprintf(w, " Releases checked %s ago", time.Since(r.Checked).Round(time.Minute))
		if !r.NextCheck.IsZero() {
			fmt.Fprintf(w, ", next in %s", time.Until(r.NextCheck).Round(time.Minute))
		}
		fmt.Fprint(w, ".")
	}
	if r.CheckErr != "" {
		fmt.Fprintf(w, " The last check failed: %s.", r.CheckErr)
	}
	if r.ImageWas != "" {
		fmt.Fprintf(w, " GitHub gave this release's image another digest on %s; it was %s.",
			r.ImageChanged.Local().Format(time.DateTime), r.ImageWas)
	}
	fmt.Fprintln(w)
	var pools []string
	for _, p := range s.Pools {
		pools = append(pools, fmt.Sprintf("%s %d of %d", p.Name, p.Used, p.Size))
	}
	if s.ContainerCPUs != "" {
		unit := "CPUs"
		if s.ContainerCPUs == "1" {
			unit = "CPU"
		}
		fmt.Fprintf(w, "Each job's container gets %s %s and %s of memory.\n", s.ContainerCPUs, unit, s.ContainerMemory)
	}
	if len(pools) > 0 {
		fmt.Fprintf(w, "Places taken: %s.", strings.Join(pools, ", "))
	}
	if s.Awake {
		fmt.Fprint(w, " The host is kept awake: a job runs.")
	}
	fmt.Fprintln(w)
	for _, t := range s.Targets {
		state := "watched"
		switch {
		case !t.Watched:
			state = "not watched yet"
		case !t.Connected:
			state = "GitHub doesn't answer"
		}
		fmt.Fprintf(w, "  %s, scale set %s: %s; GitHub counts %d assigned, %d running", t.Repo, t.Queue, state, t.Counts.Assigned, t.Counts.Running)
		if t.Refused != "" {
			fmt.Fprintf(w, "; refused: %s", t.Refused)
		}
		if !t.PausedUntil.IsZero() {
			fmt.Fprintf(w, "; paused until %s", t.PausedUntil.Format(time.TimeOnly))
		}
		fmt.Fprintln(w)
	}
	printAttempts(w, s.Attempts, "Under way:")
	if len(s.Attention) == 0 {
		fmt.Fprintln(w, "Nothing needs you.")
	} else {
		fmt.Fprintln(w, "Needs you:")
		for _, it := range s.Attention {
			fmt.Fprintf(w, "  %s (since %s): %s\n    remedy: %s\n", it.Key, it.Since.Format(time.DateTime), it.Cause, it.Remedy)
		}
	}
	printHistory(w, s.History)
	return nil
}

func printAttempts(w io.Writer, all []ledger.Attempt, title string) {
	if len(all) == 0 {
		return
	}
	fmt.Fprintln(w, title)
	for _, a := range all {
		what := string(a.Phase)
		if a.Settling {
			what = "being cleaned up"
			if a.LastError != "" {
				what += fmt.Sprintf(" (tried %d times: %s)", a.Tries, a.LastError)
			}
		}
		fmt.Fprintf(w, "  %s  %s  %s  %s, since %s\n", a.Handle, a.Repo, a.RunnerName, what, a.Began.Local().Format(time.DateTime))
	}
}

func printHistory(w io.Writer, h []ledger.Entry) {
	if len(h) == 0 {
		return
	}
	if len(h) > 5 {
		h = h[len(h)-5:]
	}
	fmt.Fprintln(w, "Last finished:")
	for _, e := range h {
		fmt.Fprintf(w, "  %s  %s  %s, %s\n", e.Ended.Local().Format(time.DateTime), e.Repo, e.Outcome, e.Ended.Sub(e.Began).Round(time.Second))
	}
}

func logs(ctx context.Context, args []string, d Deps) error {
	n, follow := 50, false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-f" || a == "--follow":
			follow = true
		case a == "-n" && i+1 < len(args):
			v, err := strconv.Atoi(args[i+1])
			if err != nil || v < 1 {
				return &usageError{"-n takes a number of lines, 1 or more"}
			}
			n, i = v, i+1
		default:
			return &usageError{fmt.Sprintf("logs: unknown argument %q", a)}
		}
	}
	fmt.Fprintf(d.Stderr, "Lines marked %q are a job's runner's: they are in part the job's, not burner's.\n", strings.TrimSpace(logbook.JobMark))
	if follow {
		err := d.Service.Client.Follow(ctx, n, d.Stdout)
		if errors.Is(err, api.ErrNotRunning) {
			return errors.New(notRunning[:len(notRunning)-1] + ", and there is nothing to follow")
		}
		return err
	}
	lines, err := d.Service.Client.Logs(ctx, n)
	if errors.Is(err, api.ErrNotRunning) {
		fmt.Fprintln(d.Stderr, notRunning)
		printService(ctx, d.Stderr, d)
		fmt.Fprintln(d.Stderr, "Its log as it was left:")
		lines, err = logbook.Tail(d.Service.LogFile, n)
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			fmt.Fprintln(d.Stderr, "(nothing: burner hasn't run here)")
		}
	} else if err != nil {
		return err
	}
	for _, l := range lines {
		fmt.Fprintln(d.Stdout, l)
	}
	return nil
}

func envCmd(ctx context.Context, args []string, d Deps) error {
	if len(args) != 1 || (args[0] != "list" && args[0] != "check") {
		return &usageError{"env takes list or check"}
	}
	if args[0] == "list" {
		envs, err := d.Service.Client.Envs(ctx)
		if errors.Is(err, api.ErrNotRunning) {
			envs, err = d.Service.Envs()
		}
		if err != nil {
			return err
		}
		for _, e := range envs {
			what := "a new container for each job"
			switch {
			case !e.Here:
				what = "not on this machine: it needs a Mac with VMPal"
			case e.Backend != "docker" && e.Template == "":
				what = "no template named: config.toml, [templates] " + e.Name
			case e.Backend != "docker":
				what = fmt.Sprintf("a clone of the VM %q for each job", e.Template)
			}
			fmt.Fprintf(d.Stdout, "%-9s %-7s pool %s of %d; %s", e.Name, e.Backend, e.Pool, e.Size, what)
			if len(e.Repos) > 0 {
				fmt.Fprintf(d.Stdout, "; serves %s", strings.Join(e.Repos, ", "))
			}
			fmt.Fprintln(d.Stdout)
		}
		return nil
	}
	checks, err := d.Service.Client.EnvCheck(ctx)
	if errors.Is(err, api.ErrNotRunning) {
		fmt.Fprintln(d.Stdout, notRunning+" Checked from here:")
		checks, err = d.Service.EnvCheck(ctx), nil
	}
	if err != nil {
		return err
	}
	return printChecks(d.Stdout, checks)
}

func doctor(ctx context.Context, args []string, d Deps) error {
	if len(args) > 0 {
		return &usageError{"doctor takes no arguments"}
	}
	checks, err := d.Service.Client.Doctor(ctx)
	if errors.Is(err, api.ErrNotRunning) {
		checks = append(d.Service.Doctor(ctx), api.Check{Name: "burner run", OK: true, Detail: "not running here"},
			serviceCheck(ctx, d, nil))
		return printChecks(d.Stdout, checks)
	}
	if err != nil {
		return err
	}
	// The checks are the running burner's: where it, under its service, found
	// what it runs. What this binary sees of it comes after.
	if s, err := d.Service.Client.Status(ctx); err == nil {
		c, _ := binaryCheck(d, s)
		checks = append(checks, serviceCheck(ctx, d, &s), c)
	}
	return printChecks(d.Stdout, checks)
}

var errChecks = errors.New("something isn't right: see above")

func printChecks(w io.Writer, checks []api.Check) error {
	bad := false
	for _, c := range checks {
		mark := "ok  "
		if !c.OK {
			mark, bad = "NO  ", true
		}
		fmt.Fprintf(w, "%s%-16s %s\n", mark, c.Name, c.Detail)
	}
	if bad {
		return errChecks
	}
	return nil
}

func tokenCmd(ctx context.Context, args []string, d Deps) error {
	if len(args) != 1 || (args[0] != "set" && args[0] != "remove") {
		return &usageError{"token takes set or remove"}
	}
	if args[0] == "remove" {
		if err := d.Tokens.Remove(ctx); err != nil {
			return err
		}
		fmt.Fprintln(d.Stdout, "burner's token is removed; burner uses gh's when gh is signed in.")
		return nil
	}
	tok, err := d.ReadSecret(d.Stderr)
	if err != nil {
		return err
	}
	if err := d.Tokens.Set(ctx, tok); err != nil {
		return err
	}
	fmt.Fprintln(d.Stdout, "Kept. burner uses it from now on, before gh's; 'burner doctor' checks that GitHub takes it. A running burner uses it from its next call to GitHub.")
	return nil
}

var _ = os.Stdin
