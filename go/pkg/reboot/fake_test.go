package reboot

// Test doubles shared across this package's tests. Every side effect the
// orchestrator has — SSH, ping, the passage of time — goes through Runner or
// Clock, so substituting these two keeps the whole engine testable without a
// network.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

// errSSHFailed stands in for any reason a connection did not complete.
var errSSHFailed = errors.New("ssh: connect to host port 22: connection refused")

// call is one command a fake runner was asked to execute.
type call struct {
	// name is the executable.
	name string
	// args are its arguments.
	args []string
	// stdin is what was piped to it.
	stdin string
	// started records whether it was dispatched rather than awaited.
	started bool
}

// line renders the call as a shell command, for assertions.
func (c call) line() string { return FormatCommand(c.name, c.args...) }

// remote returns the command sent to the far end of an ssh invocation.
func (c call) remote() string {
	if c.name != "ssh" || len(c.args) == 0 {
		return ""
	}
	return c.args[len(c.args)-1]
}

// fakeRunner scripts command results and records everything it was asked to
// run. It is safe for the concurrent use ProbeHosts makes of it.
type fakeRunner struct {
	mu sync.Mutex
	// calls is every command, in the order it was issued.
	calls []call
	// respond returns the stdout and error for a command. A nil respond
	// succeeds silently, which suits commands whose output is never read.
	respond func(c call) (string, error)
	// startErr is returned immediately by every Start call when set.
	startErr error
	// startWaitErr is sent on the channel returned by Start when set.
	startWaitErr error
	// onStart, when set, runs for each dispatched command, letting a test
	// model the effect a fire-and-forget command has on its host.
	onStart func(c call)
}

// Run records the call and returns its scripted result.
func (f *fakeRunner) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	c := call{name: name, args: args, stdin: stdin}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	respond := f.respond
	f.mu.Unlock()
	if respond == nil {
		return "", nil
	}
	return respond(c)
}

// Start records a dispatched command and applies its modelled effect.
func (f *fakeRunner) Start(ctx context.Context, name string, args ...string) (<-chan error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := call{name: name, args: args, started: true}
	f.mu.Lock()
	f.calls = append(f.calls, c)
	onStart, startErr, startWaitErr := f.onStart, f.startErr, f.startWaitErr
	f.mu.Unlock()
	if startErr != nil {
		return nil, startErr
	}
	if onStart != nil {
		onStart(c)
	}
	done := make(chan error, 1)
	if startWaitErr != nil {
		done <- startWaitErr
	}
	close(done)
	return done, nil
}

// lines returns every recorded command as a shell line.
func (f *fakeRunner) lines() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.calls))
	for _, c := range f.calls {
		out = append(out, c.line())
	}
	return out
}

// remotes returns the remote command of every ssh invocation.
func (f *fakeRunner) remotes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if remote := c.remote(); remote != "" {
			out = append(out, remote)
		}
	}
	return out
}

// countMatching counts recorded commands whose shell line contains substr.
func (f *fakeRunner) countMatching(substr string) int {
	n := 0
	for _, line := range f.lines() {
		if strings.Contains(line, substr) {
			n++
		}
	}
	return n
}

// fakeClock advances only when something ticks, so tests exercise the real
// waiting logic instantly and can assert on how long was waited.
type fakeClock struct {
	mu sync.Mutex
	// now is the current instant.
	now time.Time
	// interval is the period the monitor asked its ticker for.
	interval time.Duration
	// ticks delivers monitor samples. It is unbuffered, so a send completes
	// only once the monitor has taken the tick — which means the sweep it
	// started for the previous tick has already finished. That is what lets a
	// test drive sampling one step at a time with no sleeps and no polling.
	ticks chan time.Time
}

// newFakeClock returns a clock at a fixed, readable instant.
func newFakeClock() *fakeClock {
	return &fakeClock{
		now:      time.Date(2026, 8, 12, 9, 0, 0, 0, time.UTC),
		interval: time.Second,
		ticks:    make(chan time.Time),
	}
}

// maxFakeTicks bounds a fake ticker so a monitor waiting on something that will
// never happen fails as a test timeout with a goroutine dump, rather than
// spinning fake time forward forever.
const maxFakeTicks = 1000

// Ticker supplies monitor samples as fast as the monitor consumes them,
// advancing fake time by one interval per tick.
//
// The channel is unbuffered, so the monitor takes ticks strictly one at a time
// and the sweep for each finishes before the next arrives. Sampling therefore
// advances in lockstep with whatever the fake runner is scripted to report,
// which is what keeps these tests deterministic without any real sleeping.
func (f *fakeClock) Ticker(d time.Duration) (<-chan time.Time, func()) {
	f.mu.Lock()
	f.interval = d
	f.mu.Unlock()

	ticks := make(chan time.Time)
	stop := make(chan struct{})
	go func() {
		defer close(ticks)
		for range maxFakeTicks {
			f.mu.Lock()
			f.now = f.now.Add(d)
			now := f.now
			f.mu.Unlock()
			select {
			case ticks <- now:
			case <-stop:
				return
			}
		}
		<-stop
	}()
	return ticks, sync.OnceFunc(func() { close(stop) })
}

// Now reports the current fake time.
func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}
