package reboot

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/kballard/go-shellquote"
)

// Runner executes the external commands the orchestrator drives infrastructure
// with. It exists so tests can substitute a fake for invocations that would
// otherwise reboot real machines.
type Runner interface {
	// Run executes a command, feeding it stdin, and returns its stdout. The
	// context bounds how long the command may take.
	Run(ctx context.Context, stdin, name string, args ...string) (string, error)
	// Start dispatches a command without waiting for it to finish. Commands
	// that sever their own connection — a reboot — are started this way so a
	// dropped SSH session cannot stall the run. The returned channel receives
	// the command's completion error (if any) and closes once the process exits.
	// Cancelling ctx terminates the running process.
	Start(ctx context.Context, name string, args ...string) (<-chan error, error)
}

// ExecRunner runs commands for real.
type ExecRunner struct{}

// Run executes the command and returns its stdout, folding stderr into the
// error so a failure explains itself.
func (ExecRunner) Run(ctx context.Context, stdin, name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), formatCommandError(ctx, name, err, stderr.String())
	}
	return stdout.String(), nil
}

// Start dispatches a command and returns as soon as it is running. Stdout is
// discarded, while stderr is captured so the returned channel can report an
// unexpected command rejection (such as a sudo or permission error).
func (ExecRunner) Start(ctx context.Context, name string, args ...string) (<-chan error, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = nil
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	done := make(chan error, 1)
	// Reap the child in the background and report non-zero exits. Without
	// waiting, the orchestrator would accumulate zombie processes and miss
	// silent remote command failures.
	go func() {
		defer close(done)
		if err := cmd.Wait(); err != nil {
			done <- formatCommandError(ctx, name, err, stderr.String())
		}
	}()
	return done, nil
}

// formatCommandError builds an error from a failed command invocation, folding
// non-empty stderr while preserving the underlying error for errors.As.
func formatCommandError(ctx context.Context, name string, err error, stderr string) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%s: %w", name, ctx.Err())
	}
	detail := strings.TrimSpace(stderr)
	if detail == "" {
		return fmt.Errorf("%s: %w", name, err)
	}
	return fmt.Errorf("%s: %w: %s", name, err, detail)
}

// Clock supplies the passage of time, so tests neither sleep nor depend on the
// wall clock.
type Clock interface {
	// Now reports the current time.
	Now() time.Time
	// Ticker delivers a value every d until the returned stop is called. It is
	// what lets the reboot monitor sample on its own schedule while the rest of
	// the run proceeds, and what lets a test drive that sampling one step at a
	// time instead of racing a real ticker.
	Ticker(d time.Duration) (<-chan time.Time, func())
}

// RealClock is the production Clock.
type RealClock struct{}

// Now reports the current time.
func (RealClock) Now() time.Time { return time.Now() }

// Ticker delivers a value every d until stopped.
func (RealClock) Ticker(d time.Duration) (<-chan time.Time, func()) {
	ticker := time.NewTicker(d)
	return ticker.C, ticker.Stop
}

// syncWriter serialises writes to the writer beneath it.
//
// The monitor narrates what it sees from its own goroutine while the run
// narrates what it is doing from the caller's, and both write to the same
// place. Sharing one lock is what keeps a sampled transition from landing in
// the middle of another line — and what makes writing to a plain bytes.Buffer
// safe at all.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

// Write passes the bytes through under the lock.
func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// report writes a progress line. Progress output is best-effort, so write
// errors are deliberately ignored.
func report(out io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(out, format, args...)
}

// hostIndent sets a line one level in, under the action that announced it.
const hostIndent = "  "

// hostLine renders a progress line about one host, led by that host's name.
//
// Every line a run says about a particular host begins with the host, so the
// transcript is read down a single column of names instead of hunting for the
// subject somewhere inside each line. It matters most on the lines that echo a
// command: those carry an address, because an address is what ssh and ping take,
// and nothing else on the line says which host that address belongs to.
//
// This is the unindented form, for the monitor's observations. Those arrive on
// the sampler's own schedule rather than under any action the run announced, so
// they sit at the left margin, where a reader scanning a long run for what
// actually happened finds them among the steps that were merely attempted.
func hostLine(host, format string, args ...any) string {
	return fmt.Sprintf("%s: %s\n", host, fmt.Sprintf(format, args...))
}

// reportHost writes a progress line about one host, indented under the action
// announced above it: a command echoed under "Issuing reboot command to", a
// verdict under "Verifying boot state changed". The indentation says the line
// belongs to that step; the name says which host it is about. See hostLine.
func reportHost(out io.Writer, host, format string, args ...any) {
	report(out, "%s%s", hostIndent, hostLine(host, format, args...))
}

// FormatCommand renders an argument vector as a copy-pasteable shell line.
//
// Every command the orchestrator runs is echoed before it runs. Because the
// tool mutates infrastructure through fire-and-forget subprocesses, an operator
// watching a run can see exactly what was attempted against which host, and
// reproduce any step by hand — which only holds if the rendering is quoted
// correctly, so it is delegated rather than approximated.
func FormatCommand(name string, args ...string) string {
	return shellquote.Join(append([]string{name}, args...)...)
}
