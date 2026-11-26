package reboot

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestSSHDestination(t *testing.T) {
	tests := []struct {
		name string
		host Host
		want string
	}{
		{"name only", Host{Name: "web1"}, "web1"},
		{"address overrides name", Host{Name: "web1", Addr: "10.0.0.4"}, "10.0.0.4"},
		{"user and address", Host{Name: "web1", Addr: "10.0.0.4", User: "ops"}, "ops@10.0.0.4"},
		{"user and name", Host{Name: "web1", User: "ops"}, "ops@web1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sshDestination(tt.host); got != tt.want {
				t.Errorf("sshDestination() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSSHCommandLayout(t *testing.T) {
	host := Host{Name: "web1", Addr: "10.0.0.4", User: "ops", SSHArgs: []string{"-4", "-C"}}
	args := sshCommand(host, "uptime")

	// The remote command must be last and the destination immediately before
	// it, or ssh reads one of them as an option.
	if got := args[len(args)-1]; got != "uptime" {
		t.Errorf("last argument = %q, want the remote command", got)
	}
	if got := args[len(args)-2]; got != "ops@10.0.0.4" {
		t.Errorf("second to last argument = %q, want the destination", got)
	}

	line := FormatCommand("ssh", args...)
	for _, want := range []string{"BatchMode=yes", "ConnectTimeout=5", "StrictHostKeyChecking=accept-new", "-4 -C"} {
		if !strings.Contains(line, want) {
			t.Errorf("command %q is missing %q", line, want)
		}
	}
}

func TestRebootHosts(t *testing.T) {
	runner := &fakeRunner{}
	var out bytes.Buffer

	hosts := []Host{{Name: "web1", Addr: "10.0.0.4"}, {Name: "web2", Addr: "10.0.0.5"}}
	stop := RebootHosts(context.Background(), &out, runner, hosts)
	stop()

	if len(runner.calls) != 2 {
		t.Fatalf("issued %d commands, want 2", len(runner.calls))
	}
	for _, c := range runner.calls {
		// Rebooting severs the connection, so waiting would only ever be
		// waiting for a failure.
		if !c.started {
			t.Errorf("command %q was awaited, want it dispatched", c.line())
		}
		if c.remote() != "sudo reboot || reboot" {
			t.Errorf("remote command = %q, want the reboot fallback pair", c.remote())
		}
	}
	if !strings.Contains(out.String(), "web1, web2") {
		t.Errorf("output = %q, want both hosts announced", out.String())
	}
	// Each command is echoed as a copy-pasteable line before it runs.
	if got := strings.Count(out.String(), "$ ssh "); got != 2 {
		t.Errorf("echoed %d commands, want 2", got)
	}
}

func TestRebootHostsCustomCommand(t *testing.T) {
	runner := &fakeRunner{}
	var out bytes.Buffer

	hosts := []Host{{Name: "fw1", Addr: "10.0.0.1", Reboot: "sudo /usr/local/etc/rc.reboot"}}
	stop := RebootHosts(context.Background(), &out, runner, hosts)
	stop()

	if len(runner.calls) != 1 || runner.calls[0].remote() != "sudo /usr/local/etc/rc.reboot" {
		t.Errorf("calls = %+v, want custom reboot command", runner.calls)
	}
}

func TestRebootHostsEmpty(t *testing.T) {
	runner := &fakeRunner{}
	var out bytes.Buffer
	stop := RebootHosts(context.Background(), &out, runner, nil)
	stop()

	if len(runner.calls) != 0 {
		t.Errorf("issued %d commands for an empty tier, want none", len(runner.calls))
	}
	if out.Len() != 0 {
		t.Errorf("output = %q, want nothing for an empty tier", out.String())
	}
}

func TestRebootHostsReportsDispatchFailure(t *testing.T) {
	runner := &fakeRunner{startErr: errSSHFailed}
	var out bytes.Buffer

	stop := RebootHosts(context.Background(), &out, runner, []Host{{Name: "web1"}})
	stop()

	if !strings.Contains(out.String(), "WARNING") || !strings.Contains(out.String(), "web1") {
		t.Errorf("output = %q, want a warning naming the host", out.String())
	}
}

func TestRebootHostsReportsAsyncRemoteFailure(t *testing.T) {
	// A non-255 exit status (such as sudo refusing without a password) means the
	// remote rejected the reboot rather than severing the TCP connection.
	runner := &fakeRunner{startWaitErr: exitStatusError(t, 1, "sudo: a password is required")}
	var out bytes.Buffer

	stop := RebootHosts(context.Background(), &out, runner, []Host{{Name: "fw1"}})
	stop()

	if !strings.Contains(out.String(), "fw1: [warn] reboot command failed:") {
		t.Errorf("output = %q, want async reboot failure warning", out.String())
	}
	if !strings.Contains(out.String(), "sudo: a password is required") {
		t.Errorf("output = %q, want stderr detail surfaced", out.String())
	}
}

func TestRebootHostsIgnoresSSHDisconnectStatus255(t *testing.T) {
	// OpenSSH exits 255 when reboot severs the connection, which is expected.
	runner := &fakeRunner{startWaitErr: exitStatusError(t, 255, "Connection closed by remote host")}
	var out bytes.Buffer

	stop := RebootHosts(context.Background(), &out, runner, []Host{{Name: "fw1"}})
	stop()

	if strings.Contains(out.String(), "reboot command failed") {
		t.Errorf("output = %q, want exit status 255 ignored as normal disconnect", out.String())
	}
}

func exitStatusError(t *testing.T, code int, stderr string) error {
	t.Helper()
	cmd := fmt.Sprintf("printf '%%s\\n' %q >&2; exit %d", stderr, code)
	_, err := (ExecRunner{}).Run(context.Background(), "", "/bin/sh", "-c", cmd)
	if err == nil {
		t.Fatalf("expected non-zero exit for code %d", code)
	}
	return err
}
