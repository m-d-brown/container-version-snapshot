package reboot

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// errPingFailed stands in for a host that did not answer an echo request.
var errPingFailed = errors.New("ping: no answer from host")

// reachability is what one host answers at one point in a scripted run.
type reachability struct {
	// ping is whether it answers ICMP.
	ping bool
	// ssh is whether it accepts an SSH session.
	ssh bool
}

// up and down are the two states a host spends most of a script in.
var (
	up   = reachability{ping: true, ssh: true}
	down = reachability{}
)

// scriptedRunner walks each host through a sequence of reachability states, one
// entry per sample, holding the last entry once the script runs out.
//
// A sample is counted per ping, and the SSH probe that may follow within the
// same sweep reads the same entry — so one entry describes one whole sample of
// one host, however many commands that takes.
func scriptedRunner(script map[string][]reachability) *fakeRunner {
	var mu sync.Mutex
	samples := map[string]int{}

	state := func(host string, isPing bool) reachability {
		mu.Lock()
		defer mu.Unlock()
		seq := script[host]
		if len(seq) == 0 {
			return up
		}
		i := samples[host]
		if isPing {
			samples[host]++
		} else {
			i--
		}
		if i >= len(seq) {
			i = len(seq) - 1
		}
		if i < 0 {
			i = 0
		}
		return seq[i]
	}

	return &fakeRunner{respond: func(c call) (string, error) {
		switch c.name {
		case "ping":
			if state(c.args[len(c.args)-1], true).ping {
				return "", nil
			}
			return "", errPingFailed
		case "ssh":
			if state(c.args[len(c.args)-2], false).ssh {
				return "", nil
			}
			return "", errSSHFailed
		}
		return "", nil
	}}
}

// runMonitor watches one host through a script and returns what was observed.
func runMonitor(t *testing.T, host string, script []reachability, dropWait time.Duration) (Cycle, string) {
	t.Helper()
	var out bytes.Buffer
	runner := scriptedRunner(map[string][]reachability{host: script})

	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: host}}}, time.Second, time.Second, time.Second, dropWait)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()
	return monitor.Cycles()[host], out.String()
}

func TestMonitorObservesTheWholePowerCycle(t *testing.T) {
	// Up for two samples, gone for three, then back.
	cycle, out := runMonitor(t, "vm-a",
		[]reachability{up, up, down, down, down, up}, time.Minute)

	if !cycle.Complete() {
		t.Fatalf("Cycle = %+v, want a completed power cycle", cycle)
	}
	// The drop is the third sample and the return the sixth; the first is taken
	// before the ticker starts, so each later sample is one interval on.
	if got := cycle.DownFor(); got != 3*time.Second {
		t.Errorf("DownFor() = %v, want 3s", got)
	}
	for _, want := range []string{
		"vm-a: [down] stopped answering",
		"vm-a: [back] is back",
		"after 3s down",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to contain %q", out, want)
		}
	}
}

func TestMonitorWaitsForSSHNotPing(t *testing.T) {
	// The kernel answers ping well before sshd accepts a connection. A host is
	// not back until it can actually be used.
	pingOnly := reachability{ping: true}
	cycle, out := runMonitor(t, "vm-a",
		[]reachability{up, down, pingOnly, pingOnly, up}, time.Minute)

	if !cycle.Complete() {
		t.Fatalf("Cycle = %+v, want a completed power cycle", cycle)
	}
	// Down at sample 2, ping back at 3, SSH back at 5: the two intervening
	// samples answered ping and must not have counted as a return.
	if got := cycle.DownFor(); got != 3*time.Second {
		t.Errorf("DownFor() = %v, want the host back only once SSH answered", got)
	}
	if !strings.Contains(out, "vm-a: [ping] answers ping again") {
		t.Errorf("output = %q, want the ping-but-not-SSH stage reported", out)
	}
	if strings.Count(out, "vm-a: [ping]") != 1 {
		t.Errorf("output = %q, want the ping stage reported once, not every sample", out)
	}
}

func TestMonitorReportsAHostThatNeverDrops(t *testing.T) {
	cycle, out := runMonitor(t, "web1", []reachability{up}, 3*time.Second)

	if cycle.Dropped {
		t.Errorf("Cycle = %+v, want no drop observed", cycle)
	}
	if !cycle.StayedUp() {
		t.Errorf("StayedUp() = false, want a host that answered the whole drop wait")
	}
	if !strings.Contains(out, "web1: [warn] answered every probe") {
		t.Errorf("output = %q, want the never-dropped warning", out)
	}
	if got := strings.Count(out, "web1: [warn]"); got != 1 {
		t.Errorf("warning count = %d, want it said once rather than every sample", got)
	}
}

func TestMonitorSaysNothingOfADependentThatStaysUp(t *testing.T) {
	// A dependent is watched in case its parent takes it down, not because
	// anything was asked of it, and a parent's reboot routinely leaves one
	// untouched. Warning there flagged the ordinary case once per dependent and
	// buried the target the line exists for.
	var out bytes.Buffer
	runner := scriptedRunner(map[string][]reachability{
		"hv1":  {up, down, down, up},
		"vm-a": {up},
	})
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "hv1"}}, Dependents: []Host{{Name: "vm-a"}}},
		time.Second, time.Second, time.Second, 3*time.Second)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()

	if strings.Contains(out.String(), "[warn]") {
		t.Errorf("output = %q, want no warning about a host never told to reboot", out.String())
	}
	// It is still watched, and still waited for: the run must not hand a tier
	// on before its dependents are usable again.
	if cycle := monitor.Cycles()["vm-a"]; !cycle.Watched {
		t.Errorf("vm-a = %+v, want it watched even though it is not warned about", cycle)
	}
}

func TestMonitorStillWarnsAboutATargetAlongsideAQuietDependent(t *testing.T) {
	// The silence above must be about being a dependent, not about the tier
	// happening to have a dependent in it.
	var out bytes.Buffer
	runner := scriptedRunner(map[string][]reachability{"hv1": {up}, "vm-a": {up}})
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "hv1"}}, Dependents: []Host{{Name: "vm-a"}}},
		time.Second, time.Second, time.Second, 3*time.Second)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()

	if !strings.Contains(out.String(), "hv1: [warn] answered every probe") {
		t.Errorf("output = %q, want the target that ignored its reboot warned about", out.String())
	}
	if strings.Contains(out.String(), "vm-a: [warn]") {
		t.Errorf("output = %q, want the dependent left out of it", out.String())
	}
}

func TestMonitorTakesItsFirstSampleBeforeReturning(t *testing.T) {
	// The first sample has to be in before the caller powers anything down,
	// or the drop it is meant to catch happens unobserved.
	var out bytes.Buffer
	runner := scriptedRunner(nil)
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "vm-a"}}}, time.Second, time.Second, time.Second, time.Minute)
	defer monitor.Stop()

	if got := runner.countMatching("ping"); got == 0 {
		t.Error("StartMonitor() returned without sampling; the baseline would be missed")
	}
}

func TestMonitorStopsSamplingWhenStopped(t *testing.T) {
	var out bytes.Buffer
	runner := scriptedRunner(nil)
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "web1"}}}, time.Second, time.Second, time.Second, time.Second)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()

	settled := runner.countMatching("ping")
	// Stop waits for the sampler to exit, so nothing may probe after it returns.
	if got := runner.countMatching("ping"); got != settled {
		t.Errorf("probes went from %d to %d after Stop", settled, got)
	}
}

func TestMonitorHonoursCancellation(t *testing.T) {
	var out bytes.Buffer
	// A host that drops and never comes back would otherwise be waited on
	// forever; cancelling has to be a way out.
	runner := scriptedRunner(map[string][]reachability{"vm-a": {up, down}})
	ctx, cancel := context.WithCancel(context.Background())

	monitor := StartMonitor(ctx, &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "vm-a"}}}, time.Second, time.Second, time.Second, time.Minute)
	cancel()

	if err := monitor.WaitForReturn(ctx); err == nil {
		t.Error("WaitForReturn() = nil, want the cancellation reported")
	}
	monitor.Stop()
}

func TestMonitorReportsEachHostSeparately(t *testing.T) {
	var out bytes.Buffer
	runner := scriptedRunner(map[string][]reachability{
		"vm-a": {up, down, down, up},
		"vm-b": {up},
	})
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "vm-a"}, {Name: "vm-b"}}},
		time.Second, time.Second, time.Second, 3*time.Second)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()

	cycles := monitor.Cycles()
	if !cycles["vm-a"].Complete() {
		t.Errorf("vm-a = %+v, want a completed cycle", cycles["vm-a"])
	}
	if !cycles["vm-b"].StayedUp() {
		t.Errorf("vm-b = %+v, want a host that never dropped", cycles["vm-b"])
	}
}

func TestMonitorWithNoHostsSettlesImmediately(t *testing.T) {
	var out bytes.Buffer
	monitor := StartMonitor(context.Background(), &out, scriptedRunner(nil), newFakeClock(),
		Watchlist{}, time.Second, time.Second, time.Second, time.Minute)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()

	if out.Len() != 0 {
		t.Errorf("output = %q, want nothing said about an empty watch list", out.String())
	}
}

func TestMonitorDropWaitStartsOnlyWhenTold(t *testing.T) {
	// Sampling starts before anything is powered down, so the drop wait cannot
	// start with it: it would run out while the run was still issuing the
	// commands it is timing. That is what warned about hosts which had not been
	// asked to go anywhere yet, and let a tier settle before any host had.
	clock := newFakeClock()
	m := &Monitor{clock: clock, dropWait: 3 * time.Second}

	if m.dropWaitElapsed(clock.Now().Add(time.Hour)) {
		t.Error("a drop wait that never started counted as elapsed, an hour or not")
	}

	// Started, it runs for the configured wait and no longer.
	m.StartDropWait()
	if m.dropWaitElapsed(clock.Now().Add(2 * time.Second)) {
		t.Error("the drop wait elapsed inside the wait it was started for")
	}
	if !m.dropWaitElapsed(clock.Now().Add(4 * time.Second)) {
		t.Error("the drop wait never elapsed, a full wait past starting")
	}
}

func TestMonitorJudgesNoHostBeforeTheDropWaitStarts(t *testing.T) {
	// Until the drop wait starts the monitor still watches and still reports
	// drops; what it must not do is conclude anything from a host answering.
	var out bytes.Buffer
	runner := scriptedRunner(map[string][]reachability{"web1": {up}})
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "web1"}}}, time.Second, time.Second, time.Second, time.Second)
	defer monitor.Stop()

	if cycle := monitor.Cycles()["web1"]; cycle.DropWaitElapsed {
		t.Errorf("Cycle = %+v, want no elapsed drop wait before one started", cycle)
	}
	if cycle := monitor.Cycles()["web1"]; cycle.StayedUp() {
		t.Error("StayedUp() = true before the host had been asked to go anywhere")
	}
	if strings.Contains(out.String(), "[warn]") {
		t.Errorf("output = %q, want no verdict before the drop wait started", out.String())
	}
}

func TestCycleZeroValueIsNotEvidence(t *testing.T) {
	// A host nobody watched has not been seen to stay up. Reading the zero
	// value as evidence would fail hosts that rebooted perfectly well.
	var unwatched Cycle
	if unwatched.Complete() {
		t.Error("Complete() = true for an unwatched host")
	}
	if unwatched.StayedUp() {
		t.Error("StayedUp() = true for an unwatched host")
	}
	// Nor has one whose drop wait had not run out.
	partial := Cycle{Host: "web1", Watched: true}
	if partial.StayedUp() {
		t.Error("StayedUp() = true before the drop wait elapsed")
	}
}

func TestMonitorWaitsForTheReadinessCommand(t *testing.T) {
	// A machine accepts logins well before it is serving anything, and what the
	// tier behind it is waiting for is the service. So a host that declared a
	// readiness command is tested against that, not against a bare login.
	ready := "dig +short @127.0.0.1 example.internal"
	script := scriptedRunner(map[string][]reachability{"dns1": {up, down, down, up}})
	runner := &fakeRunner{respond: script.respond}

	var out bytes.Buffer
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "dns1", Ready: ready}}},
		time.Second, time.Second, time.Second, time.Minute)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()

	for _, remote := range runner.remotes() {
		if remote != ready {
			t.Errorf("ssh ran %q, want the declared readiness command %q", remote, ready)
		}
	}
	if len(runner.remotes()) == 0 {
		t.Error("the readiness command was never run")
	}
	if !strings.Contains(out.String(), "waiting for readiness: "+ready) {
		t.Errorf("output = %q, want the wait to name what it is waiting for", out.String())
	}
}

func TestMonitorWaitsForABareLoginByDefault(t *testing.T) {
	// A host that declared nothing is tested for a completed login, which is
	// all that can be assumed of it — and already far more than answering ping.
	script := scriptedRunner(map[string][]reachability{"web1": {up, down, up}})
	runner := &fakeRunner{respond: script.respond}

	var out bytes.Buffer
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "web1"}}},
		time.Second, time.Second, time.Second, time.Minute)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()

	for _, remote := range runner.remotes() {
		if remote != "true" {
			t.Errorf("ssh ran %q, want the default login test", remote)
		}
	}
	if !strings.Contains(out.String(), "waiting for SSH") {
		t.Errorf("output = %q, want the default wait to say SSH", out.String())
	}
}

func TestMonitorReportsWhyAReadinessCommandFailed(t *testing.T) {
	// A command that will never pass — a typo, a binary that is not installed —
	// is otherwise indistinguishable from a service still starting: both are
	// silence. One line saying why turns an unexplained wait into something an
	// operator can act on.
	inner := scriptedRunner(map[string][]reachability{"dns1": {down, {ping: true}}})
	failed := make(chan struct{})
	var once sync.Once
	runner := &fakeRunner{respond: func(c call) (string, error) {
		if c.name == "ssh" {
			once.Do(func() { close(failed) })
			return "", errors.New("sh: 1: dgi: not found")
		}
		return inner.respond(c)
	}}

	var out bytes.Buffer
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{Targets: []Host{{Name: "dns1", Ready: "dgi +short localhost"}}},
		time.Second, time.Second, time.Second, time.Minute)
	monitor.StartDropWait()
	<-failed
	monitor.Stop()

	if !strings.Contains(out.String(), "dns1: [wait] not ready yet:") {
		t.Errorf("output = %q, want the first readiness failure explained", out.String())
	}
	if !strings.Contains(out.String(), "dgi: not found") {
		t.Errorf("output = %q, want the command's own error carried through", out.String())
	}
	// Said once. Every later failure is the ordinary shape of waiting.
	if got := strings.Count(out.String(), "[wait] not ready yet"); got != 1 {
		t.Errorf("the failure is reported %d times, want once", got)
	}
}

func TestMonitorSaysNothingWhenSSHIsSimplyNotUpYet(t *testing.T) {
	// For a host with no readiness command a failed probe means sshd has not
	// started, which is the expected middle of every reboot and not news.
	_, out := runMonitor(t, "web1",
		[]reachability{up, down, {ping: true}, {ping: true}, up}, time.Minute)

	if strings.Contains(out, "[wait]") {
		t.Errorf("output = %q, want no complaint about an ordinary reboot", out)
	}
}

func TestMonitorWarnsAboutAGuestThatStayedUp(t *testing.T) {
	// A guest that answered every probe while the machine it claims to run on
	// went down contradicts the claim, and the claim is the likelier thing to
	// be wrong: a guest migrated to another hypervisor looks exactly like this.
	var out bytes.Buffer
	runner := scriptedRunner(map[string][]reachability{
		"hv1":  {up, down, down, up},
		"vm-a": {up},
	})
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{
			Targets: []Host{{Name: "hv1"}},
			Carried: []Host{{Name: "vm-a", RunsOn: "hv1"}},
		},
		time.Second, time.Second, time.Second, 3*time.Second)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()

	if !strings.Contains(out.String(), "vm-a: [warn] answered every probe while hv1 went down") {
		t.Errorf("output = %q, want the contradicted hosting reported", out.String())
	}
	if !strings.Contains(out.String(), "may no longer run there") {
		t.Errorf("output = %q, want the likely explanation offered", out.String())
	}
	if got := strings.Count(out.String(), "vm-a: [warn]"); got != 1 {
		t.Errorf("warning count = %d, want it said once rather than every sample", got)
	}
}

func TestMonitorSaysNothingOfAGuestWhoseHostStayedUp(t *testing.T) {
	// A hypervisor that ignored its own reboot explains a still-answering guest
	// completely, and already has a line of its own. Two warnings for one fault
	// would put the blame in the wrong place.
	var out bytes.Buffer
	runner := scriptedRunner(map[string][]reachability{"hv1": {up}, "vm-a": {up}})
	monitor := StartMonitor(context.Background(), &out, runner, newFakeClock(),
		Watchlist{
			Targets: []Host{{Name: "hv1"}},
			Carried: []Host{{Name: "vm-a", RunsOn: "hv1"}},
		},
		time.Second, time.Second, time.Second, 3*time.Second)
	monitor.StartDropWait()
	if err := monitor.WaitForReturn(context.Background()); err != nil {
		t.Fatalf("WaitForReturn() = %v, want nil", err)
	}
	monitor.Stop()

	if !strings.Contains(out.String(), "hv1: [warn] answered every probe") {
		t.Errorf("output = %q, want the target that never left the network reported", out.String())
	}
	if strings.Contains(out.String(), "vm-a: [warn]") {
		t.Errorf("output = %q, want no warning about the guest of a host that never went down", out.String())
	}
}

func TestMonitorCatchesSlowShutdownWhereSSHDiesBeforePing(t *testing.T) {
	// A firewall or appliance with a long service teardown can stop sshd
	// before its kernel stops answering ICMP. Checking SSH at the drop
	// deadline prevents declaring the host settled mid-shutdown.
	pingOnly := reachability{ping: true, ssh: false}
	cycle, out := runMonitor(t, "fw1",
		[]reachability{up, pingOnly, pingOnly, pingOnly, pingOnly, down, pingOnly, up},
		3*time.Second)

	if !cycle.Complete() {
		t.Fatalf("Cycle = %+v, want a completed power cycle", cycle)
	}
	if !strings.Contains(out, "fw1: [down] stopped accepting SSH") {
		t.Errorf("output = %q, want slow-shutdown SSH drop reported", out)
	}
	if strings.Contains(out, "[warn] answered every probe") {
		t.Errorf("output = %q, want no false never-dropped warning", out)
	}
	if got := strings.Count(out, "fw1: [ping] answers ping again"); got != 1 {
		t.Errorf("ping return count = %d, want 1 after the actual ICMP drop (output: %q)", got, out)
	}
	if !strings.Contains(out, "fw1: [back] is back") {
		t.Errorf("output = %q, want return confirmed once SSH came back", out)
	}
}
