package reboot

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
)

// baseSSHArgs are applied to every connection. BatchMode keeps a host that
// wants a password from hanging the run on a prompt no one is there to answer,
// and accept-new trusts an unseen host without also accepting a changed key.
var baseSSHArgs = []string{
	"-o", "BatchMode=yes",
	"-o", "ConnectTimeout=5",
	"-o", "StrictHostKeyChecking=accept-new",
}

// sshCommand builds the argument vector for running remoteCmd on a host.
func sshCommand(h Host, remoteCmd string) []string {
	args := append([]string{}, baseSSHArgs...)
	args = append(args, h.SSHArgs...)
	return append(args, sshDestination(h), remoteCmd)
}

// sshDestination renders the user@address destination for a host.
func sshDestination(h Host) string {
	if h.User != "" {
		return h.User + "@" + h.Target()
	}
	return h.Target()
}

// RebootHosts issues a reboot to each host without waiting for it.
//
// The commands are dispatched rather than awaited because rebooting severs the
// SSH connection as a matter of course: waiting would mean waiting for a
// failure that means nothing. Background watchers still collect non-disconnect
// command errors (such as sudo or permission rejections) so silent failures are
// visible immediately rather than only after the drop wait expires. Callers
// must invoke the returned cleanup function once the tier's monitoring phase
// completes.
func RebootHosts(ctx context.Context, out io.Writer, runner Runner, hosts []Host) func() {
	if len(hosts) == 0 {
		return func() {}
	}
	if _, ok := out.(*syncWriter); !ok {
		out = &syncWriter{w: out}
	}

	rebootCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup

	report(out, "Issuing reboot command to: %s\n", joinNames(hosts))
	for _, host := range hosts {
		args := sshCommand(host, host.RebootCommand())
		reportHost(out, host.Name, "$ %s", FormatCommand("ssh", args...))
		done, err := runner.Start(rebootCtx, "ssh", args...)
		if err != nil {
			reportHost(out, host.Name, "WARNING: failed to issue the reboot: %v", err)
			continue
		}
		wg.Add(1)
		go func(h Host, ch <-chan error) {
			defer wg.Done()
			err, ok := <-ch
			if !ok || err == nil || isSSHConnectionClosed(err) {
				return
			}
			if rebootCtx.Err() != nil && errors.Is(err, rebootCtx.Err()) {
				return
			}
			report(out, "%s", hostLine(h.Name, "[warn] reboot command failed: %v", err))
		}(host, done)
	}
	return func() {
		cancel()
		wg.Wait()
	}
}

// isSSHConnectionClosed reports whether err is OpenSSH's exit status 255,
// which is expected when a rebooting host tears down sshd mid-session.
func isSSHConnectionClosed(err error) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == 255
}

// joinNames renders host names as a comma-separated list.
func joinNames(hosts []Host) string {
	names := make([]string, 0, len(hosts))
	for _, host := range hosts {
		names = append(names, host.Name)
	}
	return strings.Join(names, ", ")
}
