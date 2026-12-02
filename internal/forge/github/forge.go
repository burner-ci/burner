package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/burner-ci/burner/internal/forge"
	"github.com/burner-ci/burner/internal/ledger"
)

// Forge is GitHub through runner scale sets (section 7): a queue is a scale
// set, registered on a repository, with updates off.
type Forge struct {
	API *Client // the REST API, with the token rule
	// Web is GitHub's address, from which the scale-set client finds its API.
	Web string
	// Transport carries every request of the scale-set client, behind the
	// token rule; nil is http.DefaultTransport.
	Transport http.RoundTripper
	// Backoff is the wait between attempts to open a session.
	Backoff time.Duration
	// StopGrace is how long a stopped Watch waits for its listener to end and
	// close its session; past it, Watch returns, and the listener and the
	// close finish on their own, within RequestBudget.
	StopGrace time.Duration
	// RequestBudget bounds each request of the scale-set client, retries
	// included: an acknowledgement that hangs can't hold a session for long.
	RequestBudget time.Duration
	// QueueCheck is how often a Watch asks whether its scale set still exists:
	// GitHub goes on answering the long poll of a deleted one, with nothing.
	QueueCheck time.Duration
	// QueueAsk bounds that question, GitHub's retries included: 15 seconds
	// when zero. A scale set that can't be asked about isn't gone.
	QueueAsk time.Duration
	Logger   *slog.Logger
}

// NewForge is the Forge for github.com, with a token from gh.
func NewForge() *Forge {
	return &Forge{API: New(), Web: "https://github.com", Backoff: 15 * time.Second}
}

var _ ledger.Runners = runnersOf{}

// Check is the repo check of step 3.
func (f *Forge) Check(ctx context.Context, r forge.Repo) (forge.RepoInfo, error) {
	return f.API.Check(ctx, r)
}

// RepoByID is the repository of that ID, by the name GitHub gives it now.
func (f *Forge) RepoByID(ctx context.Context, id int64) (forge.Repo, error) {
	return f.API.RepoByID(ctx, id)
}

// tokenGuard refuses any request that carries the token to anything but the
// API's scheme, host and port: the scale-set client makes requests of its own,
// to several hosts, and this holds for each of them, redirects included.
type tokenGuard struct {
	base  http.RoundTripper
	token string
	api   *url.URL
}

func (g tokenGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if g.token != "" && (req.URL.Scheme != g.api.Scheme || req.URL.Host != g.api.Host) {
		for _, vs := range req.Header {
			for _, v := range vs {
				if strings.Contains(v, g.token) {
					return nil, fmt.Errorf("%w (%s)", ErrOtherHost, req.URL.Host)
				}
			}
		}
		if strings.Contains(req.URL.String(), g.token) {
			return nil, fmt.Errorf("%w (%s)", ErrOtherHost, req.URL.Host)
		}
	}
	return g.base.RoundTrip(req)
}

// scaleset is a scale-set client for one repository, its every request behind
// the token guard.
func (f *Forge) scaleset(ctx context.Context, r forge.Repo) (*scaleset.Client, error) {
	tok, err := f.API.Token(ctx)
	if err != nil {
		return nil, err
	}
	api, err := url.Parse(f.API.Base)
	if err != nil {
		return nil, err
	}
	base := f.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc := &http.Client{Timeout: time.Minute, Transport: tokenGuard{base: base, token: tok, api: api}}
	retry := scaleset.DefaultRetryConfig()
	retry.MaxElapsed = f.RequestBudget
	if retry.MaxElapsed == 0 {
		retry.MaxElapsed = 3 * time.Minute // a long poll is under one
	}
	// A request the token rule refused is refused again: not retried.
	retry.ShouldRetry = func(ctx context.Context, resp *http.Response, err error) (bool, error) {
		if errors.Is(err, ErrOtherHost) {
			return false, err
		}
		return scaleset.DefaultShouldRetry(ctx, resp, err)
	}
	return scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     strings.TrimSuffix(f.Web, "/") + "/" + r.String(),
		PersonalAccessToken: tok,
		SystemInfo:          scaleset.SystemInfo{System: "burner", Subsystem: "burner", Version: "dev", CommitSHA: "NA"},
	}, scaleset.WithHTTPClient(hc), scaleset.WithRetry(retry))
}

func sameLabels(a, b []string) bool {
	norm := func(x []string) []string {
		y := make([]string, len(x))
		for i, s := range x {
			y[i] = strings.ToLower(s)
		}
		slices.Sort(y)
		return y
	}
	return slices.Equal(norm(a), norm(b))
}

func labelsOf(ss *scaleset.RunnerScaleSet) []string {
	var out []string
	for _, l := range ss.Labels {
		out = append(out, l.Name)
	}
	return out
}

// Queue makes sure the repository has a scale set of that name with exactly
// those labels and runner updates off, and returns it.
func (f *Forge) Queue(ctx context.Context, r forge.Repo, name string, labels []string) (forge.Queue, error) {
	if name == "" || len(labels) == 0 {
		return forge.Queue{}, errors.New("a scale set needs a name and labels")
	}
	sc, err := f.scaleset(ctx, r)
	if err != nil {
		return forge.Queue{}, err
	}
	want := &scaleset.RunnerScaleSet{Name: name, RunnerGroupID: 1, RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true}}
	for _, l := range labels {
		want.Labels = append(want.Labels, scaleset.Label{Name: l})
	}
	ss, err := sc.GetRunnerScaleSet(ctx, 1, name)
	if err != nil {
		return forge.Queue{}, fmt.Errorf("%s: looking for scale set %s: %w", r, name, err)
	}
	switch {
	case ss == nil:
		ss, err = sc.CreateRunnerScaleSet(ctx, want)
	case !sameLabels(labelsOf(ss), labels) || !ss.RunnerSetting.DisableUpdate:
		ss, err = sc.UpdateRunnerScaleSet(ctx, ss.ID, want)
	}
	if err != nil {
		return forge.Queue{}, fmt.Errorf("%s: scale set %s: %w", r, name, err)
	}
	if ss == nil || ss.ID <= 0 || !sameLabels(labelsOf(ss), labels) || !ss.RunnerSetting.DisableUpdate {
		return forge.Queue{}, fmt.Errorf("%s: GitHub's scale set %s isn't what was asked: %+v", r, name, ss)
	}
	return forge.Queue{ID: ss.ID, Name: ss.Name, Labels: labelsOf(ss)}, nil
}

// DeleteQueue deletes a scale set, and the runners still registered on it.
// Gone already is success.
func (f *Forge) DeleteQueue(ctx context.Context, r forge.Repo, id int) error {
	sc, err := f.scaleset(ctx, r)
	if err != nil {
		return err
	}
	err = sc.DeleteRunnerScaleSet(ctx, id)
	if err == nil {
		return nil
	}
	if errors.Is(err, scaleset.NotFoundError) {
		// Gone, or a 404 of something else (the registration token of a repo
		// the credential no longer sees): asked by ID, a deleted scale set
		// answers 200 with nothing.
		if _, gerr := sc.GetRunnerScaleSetByID(ctx, id); gerr != nil && errors.Is(gerr, io.EOF) {
			return nil
		}
	}
	return err
}

// ErrNotConfirmed is a scale set deleted that GitHub doesn't confirm is gone.
var ErrNotConfirmed = errors.New("deleted, and not confirmed gone")

// confirmTries and confirmWait: how long RemoveQueue asks GitHub whether a
// scale set it deleted is gone. Asked on 2026-12-01, a deleted scale set was
// gone by its name at once (0.2s), and stayed gone.
var confirmTries, confirmWait, confirmAsk = 5, time.Second, 15 * time.Second

// RemoveQueue deletes the repository's scale set of that name, if there is
// one, and the runners still registered on it (burner down, burner remove),
// then asks GitHub by its name whether it is gone: an error wrapping
// ErrNotConfirmed when GitHub still lists it or can't be asked. By its ID,
// GitHub answers alike for a scale set deleted and one that never was, so the
// name is what is asked.
func (f *Forge) RemoveQueue(ctx context.Context, r forge.Repo, name string) (found bool, err error) {
	sc, err := f.scaleset(ctx, r)
	if err != nil {
		return false, err
	}
	ss, err := sc.GetRunnerScaleSet(ctx, 1, name)
	if err != nil {
		return false, fmt.Errorf("%s: looking for scale set %s: %w", r, name, err)
	}
	if ss == nil {
		return false, nil
	}
	if err := f.DeleteQueue(ctx, r, ss.ID); err != nil {
		return true, err
	}
	var last error
	for i := range confirmTries {
		if i > 0 {
			select {
			case <-ctx.Done():
				return true, fmt.Errorf("%w: %v", ErrNotConfirmed, ctx.Err())
			case <-time.After(confirmWait):
			}
		}
		// Each ask is bounded: the client's own retries would otherwise
		// hold burner down for minutes on a GitHub that doesn't answer.
		ask, cancel := context.WithTimeout(ctx, confirmAsk)
		again, err := sc.GetRunnerScaleSet(ask, 1, name)
		cancel()
		switch {
		case err != nil:
			last = fmt.Errorf("GitHub couldn't be asked whether it is gone: %v", err)
		case again != nil:
			last = fmt.Errorf("GitHub still lists it (as scale set %d)", again.ID)
		default:
			return true, nil
		}
	}
	return true, fmt.Errorf("%w: %v", ErrNotConfirmed, last)
}

// NewRunner asks GitHub for a one-job runner on a scale set.
func (f *Forge) NewRunner(ctx context.Context, r forge.Repo, queueID int, name string) (forge.OneJobRunner, error) {
	sc, err := f.scaleset(ctx, r)
	if err != nil {
		return forge.OneJobRunner{}, err
	}
	jit, err := sc.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name}, queueID)
	if err != nil {
		return forge.OneJobRunner{}, fmt.Errorf("%s: a runner %s: %w", r, name, err)
	}
	if jit == nil || jit.Runner == nil || jit.Runner.ID <= 0 || jit.Runner.Name != name {
		return forge.OneJobRunner{}, fmt.Errorf("%s: GitHub's answer for runner %s is incomplete", r, name)
	}
	if _, err := base64.StdEncoding.DecodeString(jit.EncodedJITConfig); err != nil || len(jit.EncodedJITConfig) < 100 {
		return forge.OneJobRunner{}, fmt.Errorf("%s: GitHub's config for runner %s isn't one", r, name)
	}
	return forge.OneJobRunner{ID: int64(jit.Runner.ID), Name: name, Secret: jit.EncodedJITConfig}, nil
}

// Runners lists every runner of the repository, page by page.
func (f *Forge) Runners(ctx context.Context, r forge.Repo) ([]forge.RunnerInfo, error) {
	var out []forge.RunnerInfo
	for page := 1; ; page++ {
		var resp struct {
			Total   *int `json:"total_count"`
			Runners *[]struct {
				ID     int64  `json:"id"`
				Name   string `json:"name"`
				Status string `json:"status"`
				Busy   bool   `json:"busy"`
			} `json:"runners"`
		}
		path := fmt.Sprintf("/repos/%s/%s/actions/runners?per_page=100&page=%d", url.PathEscape(r.Owner), url.PathEscape(r.Name), page)
		if err := f.API.get(ctx, path, &resp); err != nil {
			return nil, err
		}
		if resp.Total == nil || resp.Runners == nil {
			return nil, fmt.Errorf("%s: GitHub's list of runners has no count or no list", r)
		}
		for _, x := range *resp.Runners {
			if x.ID <= 0 || x.Name == "" {
				return nil, fmt.Errorf("%s: GitHub listed a runner without an ID or a name", r)
			}
			out = append(out, forge.RunnerInfo{ID: x.ID, Name: x.Name, Status: x.Status, Busy: x.Busy})
		}
		if len(*resp.Runners) < 100 || len(out) >= *resp.Total {
			return out, nil
		}
	}
}

// FindRunner looks for a runner by its exact name.
func (f *Forge) FindRunner(ctx context.Context, r forge.Repo, name string) (int64, bool, error) {
	all, err := f.Runners(ctx, r)
	if err != nil {
		return 0, false, err
	}
	for _, x := range all {
		if strings.EqualFold(x.Name, name) {
			return x.ID, true, nil
		}
	}
	return 0, false, nil
}

// RemoveRunner removes a runner registration. Gone already is success; a runner
// with a job is not removed (ledger.ErrRunnerBusy): GitHub answers 422 and
// says the runner is still running a job. Another 422 is an error.
func (f *Forge) RemoveRunner(ctx context.Context, r forge.Repo, id int64) error {
	err := f.API.request(ctx, http.MethodDelete,
		fmt.Sprintf("/repos/%s/%s/actions/runners/%d", url.PathEscape(r.Owner), url.PathEscape(r.Name), id), nil)
	var ae *apiError
	switch {
	case err == nil, errors.Is(err, errNotFound):
		return nil
	case errors.As(err, &ae) && ae.Status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(ae.Message), "running a job"):
		return fmt.Errorf("%s: runner %d: %w (%s)", r, id, ledger.ErrRunnerBusy, ae.Message)
	}
	return err
}

// Runners is f for the ledger, which names repos as owner/name.
func (f *Forge) LedgerRunners() ledger.Runners { return runnersOf{f} }

type runnersOf struct{ f *Forge }

func (x runnersOf) FindRunner(ctx context.Context, repo, name string) (int64, bool, error) {
	r, err := forge.ParseRepo(repo)
	if err != nil {
		return 0, false, err
	}
	return x.f.FindRunner(ctx, r, name)
}

func (x runnersOf) RemoveRunner(ctx context.Context, repo string, id int64) error {
	r, err := forge.ParseRepo(repo)
	if err != nil {
		return err
	}
	return x.f.RemoveRunner(ctx, r, id)
}

// Watch listens to a scale set until ctx ends, and tells events. It holds one
// message session; when GitHub says another holds the scale set (a dead
// listener's session holds it for over a minute), it says so and tries again.
// After every new session the first event is the forge's counts with Fresh set:
// what was missed meanwhile is made up from them. capacity is the scale set's
// total, running jobs included (forge.Forge). A scale set that is gone ends
// Watch with forge.ErrNoQueue. Once Watch has returned it sends nothing more.
func (f *Forge) Watch(ctx context.Context, r forge.Repo, q forge.Queue, owner string, capacity func() int, events chan<- forge.Event) error {
	// Once Watch returns, nothing more is sent: a send holds sendMu, and
	// Watch takes it and marks itself stopped before it returns.
	var sendMu sync.Mutex
	stopped := false
	send := func(e forge.Event) bool {
		sendMu.Lock()
		defer sendMu.Unlock()
		if stopped || ctx.Err() != nil {
			return false
		}
		select {
		case events <- e:
			return true
		case <-ctx.Done():
			return false
		}
	}
	defer func() {
		sendMu.Lock()
		stopped = true
		sendMu.Unlock()
	}()
	backoff := f.Backoff
	if backoff == 0 {
		backoff = 15 * time.Second
	}
	wait := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(backoff):
			return true
		}
	}
	grace := f.StopGrace
	if grace == 0 {
		grace = 10 * time.Second
	}
	for ctx.Err() == nil {
		sc, err := f.scaleset(ctx, r)
		if err != nil {
			if !send(forge.Event{Kind: forge.EventDisconnected, Err: err}) || !wait() {
				break
			}
			continue
		}
		sess, err := sc.MessageSessionClient(ctx, q.ID, owner)
		if err != nil {
			kind := forge.EventDisconnected
			switch {
			case errors.Is(err, scaleset.NotFoundError) && queueGone(ctx, sc, q, f.QueueAsk):
				// A 404 can be the repo's registration token too (the
				// credential no longer sees it): gone only when GitHub says
				// the scale set is.
				return fmt.Errorf("%s: scale set %d: %w", r, q.ID, forge.ErrNoQueue)
			case errors.Is(err, scaleset.ConflictError):
				kind = forge.EventSessionHeld
			}
			if !send(forge.Event{Kind: kind, Err: err}) || !wait() {
				break
			}
			continue
		}
		l, err := listener.New(poller{sess, capacity}, listener.Config{ScaleSetID: q.ID, MaxRunners: max(0, capacity()), Logger: f.Logger})
		if err != nil {
			sess.Close(context.WithoutCancel(ctx))
			return err
		}
		ran := make(chan error, 1)
		go func() {
			every := f.QueueCheck
			if every == 0 {
				every = 5 * time.Minute
			}
			err := l.Run(ctx, &scaler{sess: sess, l: l, capacity: capacity, send: send, sc: sc, q: q, every: every, ask: f.QueueAsk, last: time.Now()})
			closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			sess.Close(closeCtx) // the session goes now, not in a minute
			cancel()
			ran <- err
		}()
		select {
		case err = <-ran:
		case <-ctx.Done():
			select {
			case err = <-ran:
			case <-time.After(grace):
				// An acknowledgement still going: it ends within the
				// request budget, and closes the session then.
				return ctx.Err()
			}
		}
		if ctx.Err() != nil {
			break
		}
		if errors.Is(err, errQueueGone) {
			return fmt.Errorf("%s: scale set %d: %w", r, q.ID, forge.ErrNoQueue)
		}
		if !send(forge.Event{Kind: forge.EventDisconnected, Err: err}) || !wait() {
			break
		}
	}
	return ctx.Err()
}

// poller asks capacity at the moment of each poll: the listener would tell
// the value it stored before acknowledging the last message.
type poller struct {
	*scaleset.MessageSessionClient
	capacity func() int
}

func (p poller) GetMessage(ctx context.Context, lastMessageID, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	return p.MessageSessionClient.GetMessage(ctx, lastMessageID, max(0, p.capacity()))
}

type scaler struct {
	sess     *scaleset.MessageSessionClient
	l        *listener.Listener
	capacity func() int
	send     func(forge.Event) bool
	sc       *scaleset.Client
	q        forge.Queue
	every    time.Duration
	ask      time.Duration
	last     time.Time // the last time the scale set was seen to exist
}

var errQueueGone = errors.New("the scale set is gone")

// queueGone says whether GitHub no longer has the scale set, only when it says
// so: by name (one renamed answers nil there, one deleted too) and then by ID
// (a deleted one answers 200 with an empty body; a renamed one answers
// itself). Any failure to ask is "not known to be gone". Each question is
// bounded: a check doesn't hold the message's events for long.
func queueGone(ctx context.Context, sc *scaleset.Client, q forge.Queue, bound time.Duration) bool {
	if bound == 0 {
		bound = 15 * time.Second
	}
	ask, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	ss, err := sc.GetRunnerScaleSet(ask, 1, q.Name)
	if err != nil {
		return false
	}
	if ss != nil && ss.ID == q.ID {
		return false
	}
	byID, err := sc.GetRunnerScaleSetByID(ask, q.ID)
	switch {
	case err != nil:
		return errors.Is(err, io.EOF)
	case byID == nil:
		return true
	default:
		return byID.ID != q.ID
	}
}

func stats(s *scaleset.RunnerScaleSetStatistic) forge.Stats {
	return forge.Stats{Available: s.TotalAvailableJobs, Acquired: s.TotalAcquiredJobs, Assigned: s.TotalAssignedJobs,
		Running: s.TotalRunningJobs, Registered: s.TotalRegisteredRunners, Busy: s.TotalBusyRunners, Idle: s.TotalIdleRunners}
}

var errStopped = errors.New("stopped")

func (s *scaler) Scale(ctx context.Context, m *scaleset.RunnerScaleSetMessage) error {
	if time.Since(s.last) >= s.every {
		s.last = time.Now() // a failed check is tried again at the next turn, not at every message
		if queueGone(ctx, s.sc, s.q, s.ask) {
			return errQueueGone
		}
	}
	if m == nil {
		return nil
	}
	ok := true
	if len(m.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(m.JobAvailableMessages))
		for _, j := range m.JobAvailableMessages {
			ids = append(ids, j.RunnerRequestID)
		}
		if _, err := s.sess.AcquireJobs(ctx, ids); err != nil {
			return fmt.Errorf("acquiring jobs: %w", err)
		}
	}
	for _, j := range m.JobAssignedMessages {
		ok = ok && s.send(forge.Event{Kind: forge.EventJobAssigned, JobID: j.JobID, WorkflowRunID: j.WorkflowRunID, Labels: j.RequestLabels})
	}
	for _, j := range m.JobStartedMessages {
		ok = ok && s.send(forge.Event{Kind: forge.EventJobStarted, JobID: j.JobID, RunnerName: j.RunnerName,
			RunnerID: int64(j.RunnerID), WorkflowRunID: j.WorkflowRunID})
	}
	for _, j := range m.JobCompletedMessages {
		ok = ok && s.send(forge.Event{Kind: forge.EventJobEnded, JobID: j.JobID, RunnerName: j.RunnerName,
			RunnerID: int64(j.RunnerID), Result: j.Result, WorkflowRunID: j.WorkflowRunID})
	}
	if m.Statistics != nil {
		ok = ok && s.send(forge.Event{Kind: forge.EventStats, Stats: stats(m.Statistics), Fresh: m.MessageID == listener.InitialMessageID})
	}
	if !ok {
		return errStopped
	}
	return nil
}

var _ forge.Forge = (*Forge)(nil)
