package reboot

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestPingArgs(t *testing.T) {
	tests := []struct {
		name    string
		goos    string
		timeout time.Duration
		want    string
	}{
		{"linux whole seconds", "linux", 3 * time.Second, "-c 1 -W 3 10.0.0.4"},
		// iputils -W takes whole seconds and rejects zero, so anything under a
		// second rounds up rather than silently becoming "no timeout".
		{"linux sub-second rounds up", "linux", 200 * time.Millisecond, "-c 1 -W 1 10.0.0.4"},
		{"linux zero becomes one", "linux", 0, "-c 1 -W 1 10.0.0.4"},
		{"linux fractional rounds up", "linux", 1500 * time.Millisecond, "-c 1 -W 2 10.0.0.4"},
		// BSD and macOS ping take -W in milliseconds.
		{"darwin whole seconds", "darwin", 3 * time.Second, "-c 1 -W 3000 10.0.0.4"},
		{"darwin sub-second", "darwin", 200 * time.Millisecond, "-c 1 -W 200 10.0.0.4"},
		{"darwin zero becomes one", "darwin", 0, "-c 1 -W 1 10.0.0.4"},
		{"freebsd whole seconds", "freebsd", time.Second, "-c 1 -W 1000 10.0.0.4"},
		{"freebsd sub-second", "freebsd", 200 * time.Millisecond, "-c 1 -W 200 10.0.0.4"},
		{"freebsd zero becomes one", "freebsd", 0, "-c 1 -W 1 10.0.0.4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.Join(pingArgsForOS(tt.goos, "10.0.0.4", tt.timeout), " ")
			if got != tt.want {
				t.Errorf("pingArgsForOS(%q) = %q, want %q", tt.goos, got, tt.want)
			}
		})
	}
}

func TestPingHostUsesTargetAddress(t *testing.T) {
	runner := &fakeRunner{}
	host := Host{Name: "web1", Addr: "10.0.0.4"}

	if !PingHost(context.Background(), runner, host, time.Second) {
		t.Error("PingHost() = false, want true when ping succeeds")
	}
	if got := runner.lines(); len(got) != 1 || !strings.HasSuffix(got[0], "10.0.0.4") {
		t.Errorf("commands = %v, want a ping of the host address", got)
	}
}

func TestPingHostReportsFailure(t *testing.T) {
	runner := &fakeRunner{respond: func(call) (string, error) { return "", errSSHFailed }}
	if PingHost(context.Background(), runner, Host{Name: "web1"}, time.Second) {
		t.Error("PingHost() = true, want false when ping fails")
	}
}
