package actions

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ryanmwright/careen/internal/contract"
	"github.com/ryanmwright/careen/internal/execx"
	"github.com/ryanmwright/careen/internal/inventory"
	"github.com/ryanmwright/careen/internal/probe"
	"github.com/ryanmwright/careen/internal/sshx"
)

const (
	oldSys = "/nix/store/old-system"
	newSys = "/nix/store/new-system"
)

// fakeFleet stands in for everything a deploy touches: the hosts' side of
// activate.sh, the nix commands and the probe. log is what happened, in
// order: "web1: state", "nix build web1", "nix copy web1", "web1: probe".
type fakeFleet struct {
	mu          sync.Mutex
	log         []string
	current     map[string]string // host → its running system; oldSys if unset
	unreachable map[string]bool
	events      []contract.Event
}

func (f *fakeFleet) record(what string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, what)
}

// did lists the log entries starting with prefix.
func (f *fakeFleet) did(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, l := range f.log {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

func (f *fakeFleet) index(entry string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Index(f.log, entry)
}

// fakeDeployHost plays one host's side of activate.sh.
type fakeDeployHost struct {
	f    *fakeFleet
	name string
}

func (h fakeDeployHost) Local() bool { return false }

func (h fakeDeployHost) Run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f := h.f
	f.record(h.name + ": " + args[0])
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unreachable[h.name] {
		return nil, fmt.Errorf("%w: connection timed out", sshx.ErrUnreachable)
	}
	cur := f.current[h.name]
	if cur == "" {
		cur = oldSys
	}
	switch args[0] {
	case "state":
		return []byte("current=" + cur + "\nprofile=" + cur + "\n"), nil
	case "switch":
		if f.current == nil {
			f.current = map[string]string{}
		}
		f.current[h.name] = args[1]
		return nil, nil
	case "health":
		return []byte("system_state=running\ncurrent=" + cur + "\n"), nil
	case "confirm":
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected action %v", args)
}

// nix answers nix build and nix copy, recording the host each is for.
func (f *fakeFleet) nix(_ context.Context, name string, args ...string) ([]byte, error) {
	line := strings.Join(args, " ")
	switch args[0] {
	case "build":
		_, rest, _ := strings.Cut(line, "#nixosConfigurations.")
		host, _, _ := strings.Cut(rest, ".")
		f.record("nix build " + host)
		return []byte(newSys + "\n"), nil
	case "copy":
		_, dest, _ := strings.Cut(line, "--to ssh-ng://")
		dest, _, _ = strings.Cut(dest, " ")
		f.record("nix copy " + dest)
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected command %s %s", name, line)
}

// options are deploy options that reach only the fake.
func (f *fakeFleet) options() DeployOptions {
	return DeployOptions{
		Parallel: 4, Watchdog: 5 * time.Minute, HealthTimeout: time.Second,
		Run:  f.nix,
		conn: func(h inventory.Host, _ bool) sshx.Host { return fakeDeployHost{f, h.Name} },
		probe: func(_ context.Context, h inventory.Host) (*probe.Result, error) {
			f.record(h.Name + ": probe")
			return &probe.Result{FailedUnits: []string{}}, nil
		},
	}
}

func (f *fakeFleet) emitter() *contract.Emitter {
	return contract.NewSinkEmitter("careen.events/v1", func(ev contract.Event) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.events = append(f.events, ev)
	})
}

// deploy plans and runs a deploy of hosts against the fake.
func (f *fakeFleet) deploy(t *testing.T, opts DeployOptions, hosts ...inventory.Host) (DeployDone, error) {
	t.Helper()
	var only []string
	for _, h := range hosts {
		only = append(only, h.Name)
	}
	inv := &inventory.Inventory{Flake: inventory.Flake{Ref: "/srv/fleet"}, Hosts: hosts}
	plan, err := PlanDeploy(inv, inventory.Selector{Only: only}, opts)
	if err != nil {
		t.Fatal(err)
	}
	return Deploy(context.Background(), f.emitter(), plan, nil)
}

func deployHost(name, addr string) inventory.Host {
	return inventory.Host{Name: name, Address: addr, User: "deploy", BuildOn: "local", Operation: "switch", Deploy: true}
}

func TestDeployConnectsBuildsThenSwitches(t *testing.T) {
	f := &fakeFleet{}
	done, err := f.deploy(t, f.options(), deployHost("web1", "10.0.0.21"))
	if err != nil {
		t.Fatal(err)
	}
	if len(done.Hosts) != 1 || done.Hosts[0].Status != "switched" || done.Hosts[0].Error != nil {
		t.Fatalf("result = %+v", done.Hosts)
	}
	// The first thing a deploy does is reach the host; it builds and copies
	// only then, and switches after that.
	order := []string{"web1: state", "nix build web1", "nix copy deploy@10.0.0.21", "web1: switch", "web1: confirm", "web1: probe"}
	last := -1
	for _, step := range order {
		i := f.index(step)
		if i <= last {
			t.Fatalf("%q is at %d, want after %d; log = %v", step, i, last, f.log)
		}
		last = i
	}
	if f.index("web1: state") != 0 {
		t.Errorf("the deploy didn't start by connecting; log = %v", f.log)
	}
}

func TestDeployUnreachableHostIsNotBuilt(t *testing.T) {
	f := &fakeFleet{unreachable: map[string]bool{"db1": true}}
	done, err := f.deploy(t, f.options(), deployHost("web1", "10.0.0.21"), deployHost("db1", "10.0.0.22"))
	if err == nil {
		t.Fatal("a deploy with an unreachable host succeeded")
	}
	if len(done.Hosts) != 2 {
		t.Fatalf("results = %+v", done.Hosts)
	}

	web, db := done.Hosts[0], done.Hosts[1]
	if web.Host != "web1" || web.Status != "switched" || web.Error != nil {
		t.Errorf("web1 = %+v; the reachable host should still deploy", web)
	}
	if db.Host != "db1" || db.Status != "failed" || db.Error == nil || db.Error.Code != "connect" {
		t.Fatalf("db1 = %+v (error %+v), want failed with code connect", db, db.Error)
	}
	if db.Activate != nil {
		t.Errorf("db1 has an activation result: %+v", db.Activate)
	}
	if !strings.Contains(db.Error.Message, "unreachable") {
		t.Errorf("db1's error = %q", db.Error.Message)
	}

	// Nothing was evaluated, built or copied for the host that can't be
	// reached, and it was asked for its state once.
	if got := append(f.did("nix build db1"), f.did("nix copy deploy@10.0.0.22")...); len(got) > 0 {
		t.Errorf("ran %v for an unreachable host", got)
	}
	if got := f.did("db1: "); !slices.Equal(got, []string{"db1: state"}) {
		t.Errorf("db1 saw %v, want one state call", got)
	}
	if len(f.did("nix build web1")) != 1 {
		t.Errorf("web1 wasn't built; log = %v", f.log)
	}

	// The error event names the connect step.
	var steps []string
	for _, ev := range f.events {
		if ev.Event == contract.EventError && ev.Host == "db1" {
			steps = append(steps, ev.Step)
		}
	}
	if !slices.Equal(steps, []string{"connect"}) {
		t.Errorf("db1's error events have steps %v, want [connect]", steps)
	}
}

func TestDeployRecordsEachHostsSteps(t *testing.T) {
	f := &fakeFleet{unreachable: map[string]bool{"db1": true}}
	opts := f.options()
	opts.Timings = &execx.Timings{}
	f.deploy(t, opts, deployHost("web1", "10.0.0.21"), deployHost("db1", "10.0.0.22"))

	got := map[string][]string{}
	for _, it := range opts.Timings.Items() {
		if !it.Phase {
			t.Errorf("%q isn't recorded as a step", it.What)
		}
		host, step, _ := strings.Cut(it.What, ": deploy: ")
		got[host] = append(got[host], step)
	}
	// Each host's steps in the order they ran; an unreachable host has only
	// the connect that failed.
	if want := []string{"connect", "build", "copy", "activate", "probe"}; !slices.Equal(got["web1"], want) {
		t.Errorf("web1's steps = %v, want %v", got["web1"], want)
	}
	if want := []string{"connect"}; !slices.Equal(got["db1"], want) {
		t.Errorf("db1's steps = %v, want %v", got["db1"], want)
	}
	if len(got) != 2 {
		t.Errorf("steps = %v", got)
	}

	// Without Timings nothing is recorded and nothing breaks.
	f = &fakeFleet{}
	if _, err := f.deploy(t, f.options(), deployHost("web1", "10.0.0.21")); err != nil {
		t.Fatal(err)
	}
}
