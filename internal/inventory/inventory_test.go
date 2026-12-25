package inventory

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ryanmwright/careen/internal/contract"
	"github.com/ryanmwright/careen/internal/execx"
)

const fleetJSON = `{
  "mgr": {"address":"mgr.example","buildOn":"remote","builder":"ssh-ng://b","deploy":true,"kind":"nixos","operation":"switch","rebootPolicy":"manual","tags":["vm"],"user":"admin"},
  "app1": {"address":"10.0.0.40","buildOn":"remote","builder":"ssh-ng://b","deploy":true,"kind":"nixos","operation":"switch","rebootPolicy":"auto","tags":["ci","vm"],"user":"admin"},
  "app2": {"address":"app2.example","buildOn":"remote","builder":"ssh-ng://b","deploy":true,"kind":"nixos","operation":"switch","rebootPolicy":"manual","tags":[],"user":"admin"}
}`

type fake struct {
	eval, meta string
	evalErr    error
	evalRefs   []string // what each nix eval was given
	metaCmds   []string
}

func (f *fake) run(_ context.Context, name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	switch {
	case strings.HasPrefix(cmd, "nix eval --json "):
		f.evalRefs = append(f.evalRefs, args[len(args)-1])
		return []byte(f.eval), f.evalErr
	case strings.HasPrefix(cmd, "nix flake metadata --json "):
		f.metaCmds = append(f.metaCmds, cmd)
		return []byte(f.meta), nil
	}
	return nil, errors.New("unexpected command: " + cmd)
}

func fakeRunner(eval, meta string, evalErr error) execx.Runner {
	return (&fake{eval: eval, meta: meta, evalErr: evalErr}).run
}

func TestLoad(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	f := &fake{eval: fleetJSON, meta: `{"url":"git+ssh://example/nix?ref=main&rev=abc123","revision":"abc123"}`}
	inv, err := Load(context.Background(), f.run, "git+ssh://example/nix?ref=main", false)
	if err != nil {
		t.Fatal(err)
	}
	if got := inv.names(); !slices.Equal(got, []string{"app1", "app2", "mgr"}) {
		t.Errorf("hosts = %v", got)
	}
	if inv.Flake != (Flake{Ref: "git+ssh://example/nix?ref=main", Revision: "abc123", Locked: "git+ssh://example/nix?ref=main&rev=abc123"}) {
		t.Errorf("flake = %+v", inv.Flake)
	}
	if inv.Hosts[0].RebootPolicy != "auto" || inv.Hosts[0].Address != "10.0.0.40" {
		t.Errorf("app1 = %+v", inv.Hosts[0])
	}
	// The fleet is evaluated at the locked revision, once; the second load
	// comes from the cache.
	if _, err := Load(context.Background(), f.run, "git+ssh://example/nix?ref=main", false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.evalRefs, []string{"git+ssh://example/nix?ref=main&rev=abc123#fleet"}) {
		t.Errorf("evals = %v", f.evalRefs)
	}
}

// Two loads of the same commit at once (the TUI's refresh and an action's
// dialog) evaluate the fleet once; each still resolves the ref itself.
func TestLoadConcurrentEvaluatesOnce(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var evals, metas atomic.Int32
	resolved := make(chan struct{}, 2)
	release := make(chan struct{})
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "eval" {
			evals.Add(1)
			<-release
			return []byte(fleetJSON), nil
		}
		metas.Add(1)
		resolved <- struct{}{}
		return []byte(`{"url":"git+ssh://example/nix?ref=main&rev=abc123","revision":"abc123"}`), nil
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			inv, err := Load(context.Background(), run, "git+ssh://example/nix?ref=main", true)
			if err == nil && len(inv.Hosts) != 3 {
				err = errors.New("wrong hosts")
			}
			errs[i] = err
		})
	}
	// Both have resolved the ref; give the second time to reach the
	// evaluation, where it must wait for the first.
	<-resolved
	<-resolved
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if evals.Load() != 1 || metas.Load() != 2 {
		t.Errorf("evaluated %d times and resolved %d times, want 1 and 2", evals.Load(), metas.Load())
	}
}

func TestLoadRefresh(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	f := &fake{eval: fleetJSON, meta: `{"url":"git+ssh://x?rev=abc","revision":"abc"}`}
	if _, err := Load(context.Background(), f.run, "git+ssh://x", true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.metaCmds, []string{"nix flake metadata --json --refresh git+ssh://x"}) {
		t.Errorf("metadata = %v", f.metaCmds)
	}
}

func TestLoadDirtyFlakeIsNotCached(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	f := &fake{eval: fleetJSON, meta: `{"url":"git+file:///src/nix","dirtyRevision":"abc123-dirty"}`}
	for range 2 {
		inv, err := Load(context.Background(), f.run, ".", false)
		if err != nil {
			t.Fatal(err)
		}
		if inv.Flake.Revision != "abc123" || !inv.Flake.Dirty {
			t.Errorf("flake = %+v", inv.Flake)
		}
	}
	if !slices.Equal(f.evalRefs, []string{".#fleet", ".#fleet"}) {
		t.Errorf("evals = %v", f.evalRefs)
	}
}

// A directory that isn't a repository has no commit; Nix pins it by the
// hash of its content, and that is what careen evaluates, caches and builds.
func TestLoadPathFlakeIsCachedByContent(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	const one = "path:/src/fleet?lastModified=1700000000&narHash=sha256-AAAA"
	const two = "path:/src/fleet?lastModified=1700000100&narHash=sha256-BBBB"
	f := &fake{eval: fleetJSON, meta: `{"url":"` + one + `","original":{"type":"path"}}`}
	for range 2 {
		inv, err := Load(context.Background(), f.run, "path:/src/fleet", true)
		if err != nil {
			t.Fatal(err)
		}
		if inv.Flake.Locked != one || inv.Flake.Dirty || inv.Flake.Revision != "" || inv.Flake.BuildRef() != one {
			t.Errorf("flake = %+v", inv.Flake)
		}
	}
	if last, ok := LoadLast("path:/src/fleet"); !ok || len(last.Hosts) != 3 {
		t.Errorf("LoadLast = %+v, %v", last, ok)
	}
	// Changed content is another URL, so it is evaluated again.
	f.meta = `{"url":"` + two + `","original":{"type":"path"}}`
	if _, err := Load(context.Background(), f.run, "path:/src/fleet", true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.evalRefs, []string{one + "#fleet", two + "#fleet"}) {
		t.Errorf("evals = %v", f.evalRefs)
	}
}

func TestLoadErrors(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx := context.Background()
	if _, err := Load(ctx, fakeRunner(fleetJSON, `{}`, nil), "", false); contract.ExitCode(err) != contract.ExitUsage {
		t.Errorf("no flake: err = %v", err)
	}
	if _, err := Load(ctx, fakeRunner("", `{}`, errors.New("eval failed")), ".", false); contract.ExitCode(err) != contract.ExitFailed {
		t.Errorf("eval error: err = %v", err)
	}
}

func TestSelect(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	inv, err := Load(context.Background(), fakeRunner(fleetJSON, `{"revision":"abc"}`, nil), ".", false)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		sel  Selector
		want []string
	}{
		{"all", Selector{}, []string{"app1", "app2", "mgr"}},
		{"only", Selector{Only: []string{"mgr", "app2"}}, []string{"app2", "mgr"}},
		{"except", Selector{Except: []string{"mgr"}}, []string{"app1", "app2"}},
		{"tag", Selector{Tags: []string{"vm"}}, []string{"app1", "mgr"}},
		{"tag and except", Selector{Tags: []string{"vm"}, Except: []string{"mgr"}}, []string{"app1"}},
	}
	for _, c := range cases {
		hosts, err := inv.Select(c.sel)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []string
		for _, h := range hosts {
			got = append(got, h.Name)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}

	if _, err := inv.Select(Selector{Only: []string{"nosuchhost"}}); contract.ExitCode(err) != contract.ExitUsage {
		t.Errorf("unknown host: err = %v", err)
	}
}

func TestLoadLast(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ref := "git+ssh://example/nix?ref=main"
	if _, ok := LoadLast(ref); ok {
		t.Fatal("LoadLast before any Load")
	}
	f := &fake{eval: fleetJSON, meta: `{"url":"git+ssh://example/nix?ref=main&rev=abc123","path":"/nix/store/src","revision":"abc123"}`}
	want, err := Load(context.Background(), f.run, ref, true)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := LoadLast(ref)
	if !ok {
		t.Fatal("LoadLast after Load: none")
	}
	if got.Flake != want.Flake || !slices.Equal(got.names(), want.names()) || !slices.Equal(got.Hosts[0].Tags, want.Hosts[0].Tags) {
		t.Errorf("LoadLast = %+v, want %+v", got, want)
	}
	if _, ok := LoadLast("git+ssh://example/other"); ok {
		t.Error("LoadLast of another ref")
	}
}

func TestLoadLastSkipsDirtyTree(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	f := &fake{eval: fleetJSON, meta: `{"url":"git+file:///src/nix","dirtyRevision":"abc123-dirty"}`}
	if _, err := Load(context.Background(), f.run, ".", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := LoadLast("."); ok {
		t.Error("a dirty tree was kept")
	}
}

func TestAtRevision(t *testing.T) {
	f := Flake{Locked: "git+ssh://git@git.example/fleet.git?ref=main&rev=1111111111111111111111111111111111111111"}
	want := "git+ssh://git@git.example/fleet.git?ref=main&rev=2222222222222222222222222222222222222222"
	if got := f.AtRevision("2222222222222222222222222222222222222222"); got != want {
		t.Errorf("AtRevision = %q", got)
	}
	if got := (Flake{Ref: "."}).AtRevision("2222222222222222222222222222222222222222"); got != "" {
		t.Errorf("unlocked: %q", got)
	}
}

func TestCacheEvals(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	calls := 0
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls++
		return []byte(`{"n":1}`), nil
	}
	cached := CacheEvals("git+https://git.example/repo?rev=abc", run)
	ctx := context.Background()
	for range 2 {
		out, err := cached(ctx, "nix", "eval", "--json", "git+https://git.example/repo?rev=abc#pve")
		if err != nil || string(out) != `{"n":1}` {
			t.Fatalf("out = %q, err = %v", out, err)
		}
	}
	if calls != 1 {
		t.Errorf("evaluated %d times, want 1", calls)
	}
	// Other flakes, other commands and a dirty tree aren't cached.
	cached(ctx, "nix", "eval", "--json", "git+https://git.example/repo?rev=def#pve")
	cached(ctx, "nix", "build", "git+https://git.example/repo?rev=abc#pve")
	CacheEvals("", run)(ctx, "nix", "eval", "--json", "flake#pve")
	CacheEvals("", run)(ctx, "nix", "eval", "--json", "flake#pve")
	if calls != 5 {
		t.Errorf("calls = %d, want 5", calls)
	}
}
