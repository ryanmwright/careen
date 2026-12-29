package tui

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/ryanmwright/careen/internal/actions"
	"github.com/ryanmwright/careen/internal/contract"
	"github.com/ryanmwright/careen/internal/inventory"
	"github.com/ryanmwright/careen/internal/logs"
	"github.com/ryanmwright/careen/internal/probe"
	"github.com/ryanmwright/careen/internal/reboot"
	"github.com/ryanmwright/careen/internal/repo"
	"github.com/ryanmwright/careen/internal/vulns"
)

// fakeBackend serves a fixed fleet and records what it was asked to do.
type fakeBackend struct {
	mu       sync.Mutex
	inv      *inventory.Inventory     // what Inventory serves
	invErr   error                    // or fails with
	invGate  chan struct{}            // Inventory waits on it, when set
	loads    int                      // Inventory calls
	last     *inventory.Inventory     // what LastInventory serves, when set
	answers  map[string]probe.Outcome // each host's probe, by name
	hold     map[string]chan struct{} // a host's probe waits on its channel
	probed   map[string]int           // probes per host
	deployed [][]string
	release  chan struct{} // Deploy waits on it, when set
	execs    []string
	cached   *vulns.Report
	upPlan   *actions.UpdatePlan // what PlanUpdate returns, or waits to be cancelled if nil
	updates  []string            // inputs planned, then whether pushed
}

func newFake() *fakeBackend {
	h := func(name string, deploy bool, policy string) inventory.Host {
		return inventory.Host{Name: name, Address: name + ".lan", User: "admin", Deploy: deploy, RebootPolicy: policy, BuildOn: "local", Operation: "switch", Tags: []string{}}
	}
	inv := &inventory.Inventory{
		Flake: inventory.Flake{Ref: "git+ssh://x/nix", Revision: "e9f1c070000", Locked: "git+ssh://x/nix?rev=e9f1c070000"},
		Hosts: []inventory.Host{h("app1", true, "auto"), h("mgr", false, "manual"), h("app3", true, "auto")},
	}
	res := func(rev string, pending bool, failed ...string) *probe.Result {
		r := &probe.Result{ConfigRevision: rev, CurrentSystem: "/nix/store/sys-" + rev, SystemState: "running", FailedUnits: failed, Uptime: time.Hour,
			Booted: map[string]string{"kernel": "/nix/store/k1"}, Current: map[string]string{"kernel": "/nix/store/k1"}}
		if pending {
			r.Current["kernel"] = "/nix/store/k2"
		}
		if len(failed) > 0 {
			r.SystemState = "degraded"
		}
		return r
	}
	return &fakeBackend{inv: inv, probed: map[string]int{}, hold: map[string]chan struct{}{}, answers: map[string]probe.Outcome{
		"app1": {Result: res("b72d6a1", false)},
		"mgr":  {Result: res("e9f1c070000", true, "nginx.service")},
		"app3": {Err: &contract.Error{Code: "unreachable", Message: "no route to host"}},
	}}
}

func (f *fakeBackend) LastInventory() (*inventory.Inventory, bool) { return f.last, f.last != nil }
func (f *fakeBackend) Inventory(context.Context) (*inventory.Inventory, error) {
	f.mu.Lock()
	f.loads++
	inv, err, gate := f.inv, f.invErr, f.invGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return inv, err
}

// Probe answers for every host at once, like the real prober; a host in
// hold answers when its channel is closed. A host without an answer is up.
func (f *fakeBackend) Probe(_ context.Context, hosts []inventory.Host, fn func(probe.Outcome)) {
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Go(func() {
			f.mu.Lock()
			f.probed[h.Name]++
			o, ok := f.answers[h.Name]
			gate := f.hold[h.Name]
			f.mu.Unlock()
			if !ok {
				o.Result = &probe.Result{SystemState: "running"}
			}
			if gate != nil {
				<-gate
			}
			o.Host = h
			fn(o)
		})
	}
	wg.Wait()
}

// probes is how often each of hosts was probed.
func (f *fakeBackend) probes(hosts ...string) []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]int, len(hosts))
	for i, h := range hosts {
		out[i] = f.probed[h]
	}
	return out
}

func (f *fakeBackend) PlanDeploy(inv *inventory.Inventory, only []string, mode string, self bool) (*actions.DeployPlan, error) {
	return actions.PlanDeploy(inv, inventory.Selector{Only: only}, actions.DeployOptions{Reboot: mode, RebootSelf: self})
}
func (f *fakeBackend) Deploy(_ context.Context, p *actions.DeployPlan, sink func(contract.Event)) (actions.DeployDone, error) {
	var names []string
	for _, h := range p.Targets() {
		names = append(names, h.Name)
	}
	f.mu.Lock()
	f.deployed = append(f.deployed, names)
	f.mu.Unlock()
	sink(contract.Event{Event: contract.EventProgress, Host: names[0], Step: "build", Message: "building here"})
	if f.release != nil {
		<-f.release
	}
	done := actions.DeployDone{}
	for _, n := range names {
		done.Hosts = append(done.Hosts, actions.DeployResult{Host: n, Status: "switched", RebootPending: []string{}})
	}
	return done, nil
}
func (f *fakeBackend) PlanReboot(context.Context, *inventory.Inventory, []string, string, bool) (*actions.RebootPlan, error) {
	return &actions.RebootPlan{Hosts: []actions.RebootOutcome{}}, nil
}
func (f *fakeBackend) Reboot(context.Context, *actions.RebootPlan, func(contract.Event)) (actions.RebootDone, error) {
	return actions.RebootDone{}, nil
}
func (f *fakeBackend) Rollback(context.Context, inventory.Host, func(contract.Event)) (actions.RollbackDone, error) {
	return actions.RollbackDone{}, nil
}
func (f *fakeBackend) FollowLogs(ctx context.Context, _ inventory.Host, unit string, fn func(logs.Entry)) error {
	fn(logs.Entry{Time: time.Unix(0, 0), Unit: unit, Priority: 3, Message: "bind() failed"})
	return nil
}
func (f *fakeBackend) NeedsSudo(context.Context, []inventory.Host) bool { return false }
func (f *fakeBackend) Shell(inventory.Host) *exec.Cmd                   { return exec.Command("true") }

func (f *fakeBackend) PlanGC(_ context.Context, inv *inventory.Inventory, only []string) (*actions.GCPlan, error) {
	h, _ := inv.Select(inventory.Selector{Only: only})
	res := &probe.Result{Generations: 11, StoreUsed: 7 << 30, StoreSize: 19 << 30}
	return actions.PlanGCFrom([]probe.Outcome{{Host: h[0], Result: res}}, actions.GCOptions{OlderThan: "14d"}), nil
}
func (f *fakeBackend) GC(context.Context, *actions.GCPlan, func(contract.Event)) (actions.GCDone, error) {
	return actions.GCDone{Freed: 1 << 20}, nil
}
func (f *fakeBackend) PlanExec(inv *inventory.Inventory, only []string, command string, sudo bool) (*actions.ExecPlan, error) {
	return actions.PlanExec(inv, inventory.Selector{Only: only}, command, actions.ExecOptions{Sudo: sudo})
}
func (f *fakeBackend) Exec(_ context.Context, p *actions.ExecPlan, _ func(contract.Event)) (actions.ExecDone, error) {
	f.mu.Lock()
	f.execs = append(f.execs, p.Command)
	f.mu.Unlock()
	var d actions.ExecDone
	for i, h := range p.Hosts {
		d.Hosts = append(d.Hosts, actions.ExecResult{Host: h, ExitCode: i, Stdout: "out from " + h + "\n"})
	}
	return d, nil
}
func (f *fakeBackend) Vulns(_ context.Context, _ *inventory.Inventory, only []string, _ bool, progress func(host, msg string)) (actions.VulnsReport, error) {
	progress(only[0], "scanning with vulnix")
	// app1 runs /nix/store/sys-b72d6a1 in the fake fleet.
	r := vulns.Report{Host: only[0], System: "/nix/store/sys-b72d6a1", Summary: vulns.Summary{Critical: 1, High: 2},
		Findings: []vulns.Finding{{Package: "glibc", Version: "2.42", CVEs: []vulns.CVE{{ID: "CVE-2026-5450", Score: 9.8}}}}}
	f.mu.Lock()
	f.cached = &r
	f.mu.Unlock()
	return actions.VulnsReport{Hosts: []vulns.Report{r}}, nil
}
func (f *fakeBackend) CachedVulns(host, system string) *vulns.Report {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cached != nil && f.cached.Host == host && f.cached.System == system {
		return f.cached
	}
	return nil
}

func keyMsg(k string) tea.KeyPressMsg {
	switch k {
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	}
	r := []rune(k)[0]
	return tea.KeyPressMsg{Code: r, Text: k}
}

// run feeds msg to m and then every message its commands produce, until
// none are left or a command blocks (a tick, an action still running).
func run(t *testing.T, m Model, msg tea.Msg) Model {
	t.Helper()
	queue := []tea.Msg{msg}
	for steps := 0; len(queue) > 0 && steps < 100; steps++ {
		next, cmd := m.Update(queue[0])
		m = next.(Model)
		queue = append(queue[1:], drain(cmd)...)
	}
	return m
}

// pending holds commands that were still blocked when drain gave up on
// them, like Bubble Tea's own goroutines; settle delivers what they return.
var pending []chan tea.Msg

// drain runs cmd and any batched commands, skipping ticks. A command that
// doesn't return promptly (it waits on a running action) is parked in
// pending.
func drain(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	ch := make(chan tea.Msg, 1)
	go func() { ch <- cmd() }()
	select {
	case msg := <-ch:
		return expand(msg)
	case <-time.After(200 * time.Millisecond):
		pending = append(pending, ch)
		return nil
	}
}

func expand(msg tea.Msg) []tea.Msg {
	switch msg := msg.(type) {
	case nil, tickMsg:
		return nil
	case tea.BatchMsg:
		var out []tea.Msg
		for _, c := range msg {
			out = append(out, drain(c)...)
		}
		return out
	}
	return []tea.Msg{msg}
}

// settle feeds m what parked commands return, until none are left.
func settle(t *testing.T, m Model) Model {
	t.Helper()
	for len(pending) > 0 {
		ch := pending[0]
		pending = pending[1:]
		select {
		case msg := <-ch:
			for _, msg := range expand(msg) {
				m = run(t, m, msg)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a command never returned")
		}
	}
	return m
}

func press(t *testing.T, m Model, keys ...string) Model {
	t.Helper()
	for _, k := range keys {
		m = run(t, m, keyMsg(k))
	}
	return m
}

func screen(m Model) string { return ansi.Strip(m.render()) }

// feed runs cmd and gives m what it produces, as run does for a message.
func feed(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	for _, msg := range drain(cmd) {
		m = run(t, m, msg)
	}
	return m
}

// loaded is the model after its first refresh, as far as that gets without
// waiting: a flake load or a probe the fake holds back stays in pending.
func loaded(t *testing.T, be Backend) Model {
	t.Helper()
	pending = nil
	m := New(be, 30*time.Second)
	m.width, m.height = 140, 40
	return feed(t, m, m.begin())
}

// tableRow is host's line of the table on screen s.
func tableRow(s, host string) string {
	for _, l := range strings.Split(s, "\n") {
		if f := strings.Fields(l); len(f) > 1 && (f[0] == host || f[1] == host) && f[0] != "HOST" {
			return l
		}
	}
	return ""
}

// The tick after Init mustn't start a second load while the first runs,
// and the start probes each host once.
func TestStartLoadsOnce(t *testing.T) {
	pending = nil
	f := newFake()
	m := New(f, 30*time.Second)
	m = run(t, m, tickMsg(time.Now()))
	m = feed(t, m, m.begin())
	if f.loads != 1 || !slices.Equal(f.probes("app1", "mgr", "app3"), []int{1, 1, 1}) {
		t.Errorf("%d flake loads, probes %v; want 1 and one each", f.loads, f.probes("app1", "mgr", "app3"))
	}
	if !strings.Contains(screen(m), "updated") {
		t.Errorf("header after load:\n%s", screen(m))
	}
}

// The last fleet's hosts are probed and shown while the flake still loads.
// The new revision then only changes drift: no host is probed twice.
func TestStartShowsLastFleet(t *testing.T) {
	f := newFake()
	old := *f.inv
	old.Flake.Revision = "b72d6a1"
	f.last = &old
	f.invGate = make(chan struct{})

	m := loaded(t, f)
	s := screen(m)
	if !strings.Contains(s, "@ b72d6a1") || !strings.Contains(s, "refreshing…") {
		t.Errorf("last fleet:\n%s", s)
	}
	if !strings.Contains(tableRow(s, "app1"), "current") || !strings.Contains(tableRow(s, "mgr"), "differs") || !strings.Contains(tableRow(s, "app3"), "unreachable") {
		t.Errorf("rows while the flake loads:\n%s", s)
	}

	close(f.invGate)
	m = settle(t, m)
	s = screen(m)
	if !strings.Contains(s, "@ e9f1c07") || strings.Contains(s, "refreshing…") || !strings.Contains(s, "updated") {
		t.Errorf("after the flake load:\n%s", s)
	}
	if !strings.Contains(tableRow(s, "app1"), "differs") || !strings.Contains(tableRow(s, "mgr"), "current") {
		t.Errorf("drift against the new revision:\n%s", s)
	}
	if f.loads != 1 || !slices.Equal(f.probes("app1", "mgr", "app3"), []int{1, 1, 1}) {
		t.Errorf("%d flake loads, probes %v; want 1 and one each", f.loads, f.probes("app1", "mgr", "app3"))
	}
	late := run(t, m, lastMsg{&old})
	if s := screen(late); !strings.Contains(s, "@ e9f1c07") {
		t.Errorf("late last fleet replaced the flake:\n%s", s)
	}
}

// A host that doesn't answer holds back only its own row, which says so.
func TestSlowHostDoesNotHoldRows(t *testing.T) {
	f := newFake()
	f.hold["mgr"] = make(chan struct{})
	m := loaded(t, f)
	s := screen(m)
	if !strings.Contains(tableRow(s, "app1"), "b72d6a1") || !strings.Contains(tableRow(s, "app3"), "unreachable: no route to host") {
		t.Errorf("rows of the hosts that answered:\n%s", s)
	}
	if !strings.Contains(tableRow(s, "mgr"), "probing…") || !strings.Contains(s, "refreshing…") {
		t.Errorf("row of the host still being probed:\n%s", s)
	}
	// Its detail pane and the keys that read a host's state cope too.
	m = press(t, m, "down", "tab", "space")
	if s := screen(m); !strings.Contains(s, "HOST mgr") || m.inUnits || !slices.Equal(m.marks, []string{"mgr"}) {
		t.Errorf("detail of the host still being probed: inUnits=%v marks=%v\n%s", m.inUnits, m.marks, s)
	}
	// The refresh isn't over, so a tick doesn't start another, however late.
	at := time.Now().Add(time.Hour)
	m.now = func() time.Time { return at }
	m = run(t, m, tickMsg(at))
	if f.loads != 1 {
		t.Errorf("%d flake loads while a probe was running, want 1", f.loads)
	}

	close(f.hold["mgr"])
	m = settle(t, m)
	s = screen(m)
	if !strings.Contains(tableRow(s, "mgr"), "degraded") || !strings.Contains(s, "needed: kernel") || strings.Contains(s, "probing…") {
		t.Errorf("after it answered:\n%s", s)
	}
	if strings.Contains(s, "refreshing…") || !m.refreshed.Equal(at) {
		t.Errorf("refresh not finished: refreshed=%v\n%s", m.refreshed, s)
	}
}

// A refresh probes the hosts it knows at once; when the flake lands, only
// hosts that are new or moved are probed, and hosts that left go.
func TestRefreshFollowsInventory(t *testing.T) {
	f := newFake()
	m := loaded(t, f)
	next := *f.inv
	next.Hosts = nil
	for _, h := range f.inv.Hosts {
		switch h.Name {
		case "app3":
			continue
		case "mgr":
			h.Address = "10.0.0.21"
		}
		next.Hosts = append(next.Hosts, h)
	}
	next.Hosts = append(next.Hosts, inventory.Host{Name: "web1", Address: "web1.example", User: "admin", Tags: []string{}})
	f.inv = &next

	m = press(t, m, "g")
	s := screen(m)
	if tableRow(s, "app3") != "" || !strings.Contains(tableRow(s, "web1"), "running") || !strings.Contains(tableRow(s, "mgr"), "degraded") {
		t.Errorf("table after the inventory changed:\n%s", s)
	}
	// app1: at start and in the refresh. app3: the same, before it left.
	// mgr: once more at its new address. web1: once.
	if got := f.probes("app1", "app3", "mgr", "web1"); !slices.Equal(got, []int{2, 2, 3, 1}) {
		t.Errorf("probes of app1, app3, mgr, web1 = %v, want [2 2 3 1]", got)
	}
	if h, _ := m.host("mgr"); h.Address != "10.0.0.21" || m.outcomes["mgr"].Host.Address != "10.0.0.21" {
		t.Errorf("mgr: host %+v, outcome for %s", h, m.outcomes["mgr"].Host.Address)
	}
	if strings.Contains(s, "refreshing…") {
		t.Errorf("still refreshing:\n%s", s)
	}
}

// When the flake can't be loaded, the hosts already known are still probed.
func TestRefreshProbesWhenFlakeFails(t *testing.T) {
	f := newFake()
	m := loaded(t, f)
	f.invErr = errors.New("evaluation failed")
	f.answers["app1"] = probe.Outcome{Err: &contract.Error{Code: "timeout", Message: "no answer within 15s"}}
	m = press(t, m, "g")
	s := screen(m)
	if !strings.Contains(s, "refresh failed: evaluation failed") || strings.Contains(s, "refreshing…") {
		t.Errorf("header:\n%s", s)
	}
	if !strings.Contains(tableRow(s, "app1"), "timeout: no answer within 15s") {
		t.Errorf("app1 wasn't probed again:\n%s", s)
	}
}

// What a replaced refresh still sends doesn't touch the table.
func TestOldRoundIsDropped(t *testing.T) {
	m := loaded(t, newFake())
	h, _ := m.host("app1")
	stale := outcomeMsg{round: m.round - 1, o: probe.Outcome{Host: h, Err: &contract.Error{Code: "timeout", Message: "old"}}}
	m = run(t, m, stale)
	m = run(t, m, flakeMsg{round: m.round - 1, err: errors.New("old failure")})
	m = run(t, m, probedMsg{round: m.round - 1})
	if s := screen(m); strings.Contains(s, "old") || !strings.Contains(tableRow(s, "app1"), "b72d6a1") || m.probing != 0 {
		t.Errorf("an old round changed the model: probing=%d\n%s", m.probing, s)
	}
}

func TestTableAndDetail(t *testing.T) {
	m := loaded(t, newFake())
	s := screen(m)
	for _, want := range []string{"flake git+ssh://x/nix @ e9f1c07", "app1", "b72d6a1", "differs", "unreachable: no route to host", "HOST app1", "failed     none"} {
		if !strings.Contains(s, want) {
			t.Errorf("screen lacks %q:\n%s", want, s)
		}
	}
	m = press(t, m, "down")
	if s := screen(m); !strings.Contains(s, "HOST mgr") || !strings.Contains(s, "nginx.service") || !strings.Contains(s, "needed: kernel") {
		t.Errorf("mgr detail:\n%s", s)
	}
}

func TestMarksKeepOrderAndSurviveRefresh(t *testing.T) {
	be := newFake()
	m := loaded(t, be)
	m = press(t, m, "down", "down", "space", "up", "up", "space")
	if !slices.Equal(m.marks, []string{"app3", "app1"}) {
		t.Fatalf("marks = %v", m.marks)
	}
	if !slices.Equal(m.targets(), []string{"app3", "app1"}) {
		t.Errorf("targets = %v", m.targets())
	}
	// A refresh where app3 left the inventory drops its mark and keeps
	// the cursor on app1.
	next := *be.inv
	next.Hosts = slices.DeleteFunc(slices.Clone(next.Hosts), func(h inventory.Host) bool { return h.Name == "app3" })
	be.inv = &next
	m = press(t, m, "g")
	if !slices.Equal(m.marks, []string{"app1"}) || m.cursorHost != "app1" {
		t.Errorf("after refresh: marks=%v cursor=%s", m.marks, m.cursorHost)
	}
	m = press(t, m, "A")
	if len(m.marks) != 0 {
		t.Errorf("A left marks %v", m.marks)
	}
}

func TestDeployDialogAndRun(t *testing.T) {
	be := newFake()
	be.release = make(chan struct{})
	m := loaded(t, be)
	m = press(t, m, "down", "space", "up", "space", "d")
	s := screen(m)
	if !strings.Contains(s, "DEPLOY") || !strings.Contains(s, "mgr") || !strings.Contains(s, "this machine") && !strings.Contains(s, "build local") {
		t.Fatalf("dialog:\n%s", s)
	}
	if m.confirm.reboot != "" {
		t.Errorf("default reboot mode = %q", m.confirm.reboot)
	}
	m = press(t, m, "p")
	if m.confirm.reboot != reboot.Policy || m.confirm.deploy.Reboot != reboot.Policy {
		t.Errorf("p: reboot = %q / plan %q", m.confirm.reboot, m.confirm.deploy.Reboot)
	}

	m = press(t, m, "y")
	if !m.running || m.mode != modeNormal {
		t.Fatalf("not running after y: mode=%v", m.mode)
	}
	be.mu.Lock()
	got := be.deployed
	be.mu.Unlock()
	// mgr was named (marked), so it deploys despite deploy = false, in mark order.
	if len(got) != 1 || !slices.Equal(got[0], []string{"mgr", "app1"}) {
		t.Errorf("deployed = %v", got)
	}
	if s := screen(m); !strings.Contains(s, "building here") || !strings.Contains(s, "deploy running") {
		t.Errorf("activity:\n%s", s)
	}
	// Other actions wait while one runs.
	m = press(t, m, "r")
	if m.mode != modeNormal || !strings.Contains(m.flash, "running") {
		t.Errorf("r while running: mode=%v flash=%q", m.mode, m.flash)
	}
	// Quitting asks first.
	m = press(t, m, "q")
	if m.mode != modeQuit {
		t.Errorf("q while running: mode=%v", m.mode)
	}
	m = press(t, m, "n")

	close(be.release)
	m = settle(t, m)
	if m.running || !strings.Contains(m.flash, "mgr switched") {
		t.Errorf("after done: running=%v flash=%q", m.running, m.flash)
	}
}

func TestLogsOfFailedUnit(t *testing.T) {
	m := loaded(t, newFake())
	m = press(t, m, "down", "tab", "l")
	if m.mode != modeLogs || m.logs.unit != "nginx.service" || m.logs.host != "mgr" {
		t.Fatalf("logs: mode=%v %+v", m.mode, m.logs)
	}
	if s := screen(m); !strings.Contains(s, "LOGS mgr nginx.service") || !strings.Contains(s, "bind() failed") {
		t.Errorf("logs screen:\n%s", s)
	}
	m = press(t, m, "f")
	if m.logs.follow {
		t.Error("f didn't pause")
	}
	m = press(t, m, "esc")
	if m.mode != modeNormal {
		t.Errorf("esc: mode=%v", m.mode)
	}
}

func TestStaleMarker(t *testing.T) {
	m := loaded(t, newFake())
	at := m.refreshed
	m.now = func() time.Time { return at.Add(2*m.interval + time.Second) }
	if s := screen(m); !strings.Contains(s, "stale: last update") {
		t.Errorf("no stale marker:\n%s", s)
	}
}

func TestExecPromptAndOutput(t *testing.T) {
	be := newFake()
	m := loaded(t, be)
	m = press(t, m, "space", "down", "space", "x")
	if m.mode != modeInput {
		t.Fatalf("x: mode=%v", m.mode)
	}
	for _, r := range "df -h" {
		m = run(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m = press(t, m, "tab")
	if !m.extra.sudo || !strings.Contains(screen(m), "EXEC on app1, mgr") {
		t.Fatalf("prompt: sudo=%v\n%s", m.extra.sudo, screen(m))
	}
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.mode != modeConfirm || m.confirm.execPlan == nil || m.confirm.execPlan.Command != "df -h" || !m.confirm.execPlan.Sudo {
		t.Fatalf("confirm: mode=%v plan=%+v err=%v", m.mode, m.confirm.execPlan, m.confirm.err)
	}
	if s := screen(m); !strings.Contains(s, "as root") || !strings.Contains(s, "$ df -h") {
		t.Errorf("exec dialog:\n%s", s)
	}
	m = press(t, m, "y")
	m = settle(t, m)
	if m.mode != modeExecOut || m.extra.execDone == nil || len(be.execs) != 1 {
		t.Fatalf("after run: mode=%v execs=%v", m.mode, be.execs)
	}
	if s := screen(m); !strings.Contains(s, "out from app1") || !strings.Contains(s, "exit 0") {
		t.Errorf("output view:\n%s", s)
	}
	m = press(t, m, "tab")
	if s := screen(m); !strings.Contains(s, "out from mgr") || !strings.Contains(s, "exit 1") {
		t.Errorf("second host:\n%s", s)
	}
	m = press(t, m, "esc")
	if m.mode != modeNormal || !strings.Contains(m.flash, "1 ok, 1 failed") {
		t.Errorf("back: mode=%v flash=%q", m.mode, m.flash)
	}
}

func TestGCDialog(t *testing.T) {
	m := loaded(t, newFake())
	m = press(t, m, "G")
	if s := screen(m); !strings.Contains(s, "GC") || !strings.Contains(s, "11 generations") || !strings.Contains(s, "collect on 1 host") {
		t.Errorf("gc dialog:\n%s", s)
	}
	m = press(t, m, "y")
	m = settle(t, m)
	if !strings.Contains(m.flash, "gc: freed 1.0 MiB") {
		t.Errorf("flash = %q", m.flash)
	}
}

func TestVulnsViewAndColumn(t *testing.T) {
	m := loaded(t, newFake())
	if strings.Contains(screen(m), "1C 2H") {
		t.Fatal("VULNS shown before any scan")
	}
	m = press(t, m, "v")
	m = settle(t, m)
	if m.mode != modeVulns {
		t.Fatalf("mode = %v", m.mode)
	}
	s := screen(m)
	if !strings.Contains(s, "1C 2H") || !strings.Contains(s, "glibc 2.42") || !strings.Contains(s, "CVE-2026-5450") {
		t.Errorf("vulns view:\n%s", s)
	}
	// The fake scanned system /nix/store/sys-b72d6a1, app1's.
	m = press(t, m, "esc")
	if s := screen(m); !strings.Contains(s, "1C 2H") || !strings.Contains(s, "vulns      1C 2H") {
		t.Errorf("column and detail after scan:\n%s", s)
	}
}

// --- onboarding, keys and secrets ---

type onboardCalls struct {
	registered []string
	set        [][3]string
	added      []string
}

var obCalls onboardCalls

func (f *fakeBackend) Keys(context.Context) (actions.KeysReport, error) {
	return actions.KeysReport{Hosts: []actions.KeyState{
		{Host: "app1", Anchor: "app1_host", Recorded: "age1aaaaaaaaaaaaaaaaaaaaaaaa", Live: "age1aaaaaaaaaaaaaaaaaaaaaaaa", State: actions.KeyOK},
		{Host: "mgr", Anchor: "mgr_host", Recorded: "age1REPLACEME_MGR", Live: "age1bbbbbbbbbbbbbbbbbbbbbbbb", State: actions.KeyPlaceholder},
	}}, nil
}
func (f *fakeBackend) MasterKey(context.Context) error { return nil }
func (f *fakeBackend) RegisterKey(_ context.Context, host string, _ bool, sink func(contract.Event)) error {
	sink(contract.Event{Event: contract.EventProgress, Host: host, Step: "key", Message: "recorded"})
	obCalls.registered = append(obCalls.registered, host)
	return nil
}
func (f *fakeBackend) RekeyHost(context.Context, string, func(contract.Event)) error { return nil }
func (f *fakeBackend) Secrets(context.Context) (actions.SecretsReport, error) {
	return actions.SecretsReport{Hosts: []actions.HostSecrets{
		{Host: "app3", Files: []actions.SecretFile{{Path: "secrets/hosts/app3/secrets.yaml", Names: []string{"app3_token"}, Missing: []string{}}}},
	}}, nil
}
func (f *fakeBackend) SetSecret(_ context.Context, host, file, name, value string) (bool, error) {
	obCalls.set = append(obCalls.set, [3]string{host, name, value})
	return false, nil
}
func (f *fakeBackend) UnsetSecret(context.Context, string, string, string) error { return nil }
func (f *fakeBackend) EditSecrets(context.Context, string, string) (*exec.Cmd, error) {
	return exec.Command("true"), nil
}
func (f *fakeBackend) AddStatus(_ context.Context, v repo.HostVars) (actions.AddStatus, error) {
	return actions.AddStatus{Host: v.Name, Steps: []actions.AddStep{{ID: actions.StepModule, Title: "host module", State: actions.StepTodo}}}, nil
}
func (f *fakeBackend) PreviewAdd(_ context.Context, v repo.HostVars) (actions.AddPreview, error) {
	return actions.AddPreview{Module: "# " + v.Name + " at " + v.Address + "\n", SopsLines: []string{"  - &" + v.Name + "_host age1REPLACEME_WEB1"}}, nil
}
func (f *fakeBackend) Add(_ context.Context, v repo.HostVars, sink func(contract.Event)) (actions.AddStatus, error) {
	obCalls.added = append(obCalls.added, v.Name+"@"+v.Address)
	sink(contract.Event{Event: contract.EventProgress, Host: v.Name, Step: "module", Message: "writing"})
	return actions.AddStatus{Host: v.Name, Steps: []actions.AddStep{{ID: actions.StepModule, Title: "host module", State: actions.StepDone}}}, nil
}
func (f *fakeBackend) ScanKey(context.Context, string) (string, error) { return "age1livekey", nil }
func (f *fakeBackend) PlanDeployWorktree(_ context.Context, host, as string) (*actions.DeployPlan, error) {
	inv := f.inv
	return actions.PlanDeploy(inv, inventory.Selector{Only: []string{"app1"}}, actions.DeployOptions{As: as, AllowDirty: true})
}
func (f *fakeBackend) GitDiff() *exec.Cmd { return exec.Command("true") }

func typeText(t *testing.T, m Model, s string) Model {
	for _, r := range s {
		m = run(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	return m
}

func TestKeysViewRegisters(t *testing.T) {
	obCalls = onboardCalls{}
	m := loaded(t, newFake())
	m = press(t, m, "K")
	s := screen(m)
	if m.mode != modeKeys || !strings.Contains(s, "placeholder") || !strings.Contains(s, "master key: available") {
		t.Fatalf("keys view:\n%s", s)
	}
	m = press(t, m, "down")
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.mode != modeConfirm || m.confirm.kind != actRegister || !strings.Contains(screen(m), "REGISTER KEY") {
		t.Fatalf("confirm: mode=%v\n%s", m.mode, screen(m))
	}
	m = press(t, m, "y")
	m = settle(t, m)
	if m.mode != modeKeys || len(obCalls.registered) != 1 || obCalls.registered[0] != "mgr" {
		t.Errorf("after: mode=%v registered=%v", m.mode, obCalls.registered)
	}
}

func TestSecretsViewSetsWithMaskedValue(t *testing.T) {
	obCalls = onboardCalls{}
	m := loaded(t, newFake())
	m = press(t, m, "S")
	if s := screen(m); !strings.Contains(s, "app3_token") || !strings.Contains(s, "names only") {
		t.Fatalf("secrets view:\n%s", s)
	}
	m = press(t, m, "n")
	m = typeText(t, m, "api_key")
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = typeText(t, m, "hunter2")
	if strings.Contains(screen(m), "hunter2") {
		t.Fatal("the value was echoed")
	}
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = settle(t, m)
	if len(obCalls.set) != 1 || obCalls.set[0] != [3]string{"app3", "api_key", "hunter2"} {
		t.Errorf("set = %v", obCalls.set)
	}
}

func TestAddWizard(t *testing.T) {
	obCalls = onboardCalls{}
	m := loaded(t, newFake())
	m = press(t, m, "+")
	m = typeText(t, m, "Web1")
	m = press(t, m, "tab")
	if !strings.Contains(screen(m), "lower-case letters") {
		t.Errorf("no name problem shown:\n%s", screen(m))
	}
	m = press(t, m, "up")
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyBackspace})
	m = typeText(t, m, "web1")
	m = press(t, m, "tab")
	m = typeText(t, m, "10.0.0.20")
	m = press(t, m, "tab")
	m = settle(t, m)
	if !strings.Contains(screen(m), "host key age1livekey") {
		t.Errorf("key check:\n%s", screen(m))
	}
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = settle(t, m)
	s := screen(m)
	if m.onboard.wiz.stage != wizPreview || !strings.Contains(s, "&web1_host") || !strings.Contains(s, "# web1 at 10.0.0.20") {
		t.Fatalf("preview (stage %d):\n%s", m.onboard.wiz.stage, s)
	}
	m = press(t, m, "y")
	m = settle(t, m)
	if m.onboard.wiz.stage != wizFinished || len(obCalls.added) != 1 || obCalls.added[0] != "web1@10.0.0.20" {
		t.Fatalf("after run: stage=%d added=%v\n%s", m.onboard.wiz.stage, obCalls.added, screen(m))
	}
	// d asks who to connect as, then opens the deploy dialog for the
	// working tree.
	m = press(t, m, "d")
	m = typeText(t, m, "mgr")
	m = run(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	m = settle(t, m)
	if m.mode != modeConfirm || m.confirm.kind != actDeploy || m.confirm.returnMode != modeAdd {
		t.Errorf("deploy: mode=%v kind=%v", m.mode, m.confirm.kind)
	}
}

func TestRebootSelfToggle(t *testing.T) {
	defer func(old string) { actions.ThisHost = old }(actions.ThisHost)
	actions.ThisHost = "mgr"
	m := loaded(t, newFake())
	m = press(t, m, "down", "space", "d", "p")
	s := screen(m)
	if !strings.Contains(s, "also reboot this machine") || m.confirm.self || m.confirm.deploy.RebootSelf {
		t.Fatalf("default: self=%v\n%s", m.confirm.self, s)
	}
	m = press(t, m, "s")
	if !m.confirm.self || !m.confirm.deploy.RebootSelf || !strings.Contains(screen(m), "this machine will reboot last") {
		t.Errorf("after s: self=%v plan=%v", m.confirm.self, m.confirm.deploy.RebootSelf)
	}
}
