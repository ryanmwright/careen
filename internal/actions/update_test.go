package actions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ryanmwright/careen/internal/contract"
	"github.com/ryanmwright/careen/internal/execx"
)

// updateFixture is a checkout with a remote, and a runner with real git and
// a fake nix whose `flake update` moves nixpkgs from a… to b….
type updateFixture struct {
	t      *testing.T
	dir    string
	origin string
	broken string   // a host that doesn't evaluate
	local  bool     // careen deploys the checkout, not the remote
	nix    []string // nix commands run
}

func lockWith(rev string) string {
	return `{"root":"root","nodes":{"root":{"inputs":{"nixpkgs":"nixpkgs"}},"nixpkgs":{"locked":{"rev":"` + rev + `"}}}}`
}

var oldLock, newLock = lockWith("aaaaaaaaaaaa"), lockWith("bbbbbbbbbbbb")

func newUpdateFixture(t *testing.T) *updateFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for k, v := range map[string]string{"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_SYSTEM": "/dev/null",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"} {
		t.Setenv(k, v)
	}
	root := t.TempDir()
	f := &updateFixture{t: t, dir: filepath.Join(root, "fleet"), origin: filepath.Join(root, "origin.git")}
	f.gitIn(root, "init", "-q", "--bare", "-b", "main", f.origin)
	f.gitIn(root, "init", "-q", "-b", "main", f.dir)
	f.write("flake.nix", "{}")
	f.write("flake.lock", oldLock)
	f.git("add", ".")
	f.git("commit", "-qm", "fleet")
	f.git("remote", "add", "origin", f.origin)
	f.git("push", "-qu", "origin", "main")
	return f
}

func (f *updateFixture) gitIn(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
func (f *updateFixture) git(args ...string) string { f.t.Helper(); return f.gitIn(f.dir, args...) }
func (f *updateFixture) write(name, s string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(s), 0o644); err != nil {
		f.t.Fatal(err)
	}
}
func (f *updateFixture) lock() string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "flake.lock"))
	return string(b)
}

func (f *updateFixture) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if name != "nix" {
		return execx.Run(ctx, name, args...)
	}
	line := strings.Join(args, " ")
	switch {
	case strings.HasPrefix(line, "flake metadata"):
		url, rev := "ssh://git@git.example/fleet", ""
		if f.local {
			url, rev = "file://"+f.dir, f.git("rev-parse", "HEAD")
		} else {
			rev = f.gitIn(f.origin, "rev-parse", "main")
		}
		return json.Marshal(map[string]any{"url": "git+" + url + "?rev=" + rev, "revision": rev, "original": map[string]string{"type": "git", "url": url}})
	case strings.HasPrefix(line, "flake update"):
		f.nix = append(f.nix, line)
		return nil, os.WriteFile(args[slices.Index(args, "--output-lock-file")+1], []byte(newLock), 0o644)
	case strings.Contains(line, "#fleet"):
		return []byte(`{"db1":{},"web1":{}}`), nil
	case f.broken != "" && strings.Contains(line, "#nixosConfigurations."+f.broken+"."):
		return nil, errors.New("error: an option was removed")
	case strings.Contains(line, "#nixosConfigurations."):
		return []byte("/nix/store/x.drv"), nil
	}
	return nil, fmt.Errorf("unexpected nix %s", line)
}

func (f *updateFixture) plan(o UpdateOptions) (*UpdatePlan, error) {
	return PlanUpdate(context.Background(), f.run, f.dir, "git+ssh://git@git.example/fleet", o, func(string, string, string) {})
}
func (f *updateFixture) update(p *UpdatePlan, push bool) (UpdateDone, error) {
	return Update(context.Background(), contract.NewSinkEmitter("test/v1", func(contract.Event) {}), f.run, p, push)
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil || contract.ErrorObject(err).Code != code {
		t.Errorf("err = %v, want code %q", err, code)
	}
}

func TestUpdateCommitsOnlyTheLockAndPushes(t *testing.T) {
	f := newUpdateFixture(t)
	f.write("flake.nix", "{ edited = 1; }")
	f.write("staged", "x")
	f.git("add", "staged")
	p, err := f.plan(UpdateOptions{Inputs: []string{"nixpkgs"}})
	if err != nil {
		t.Fatal(err)
	}
	if f.lock() != oldLock {
		t.Error("planning changed flake.lock")
	}
	if len(p.Changes) != 1 || p.PushTo != "origin main" || !slices.Equal(p.Checked, []string{"db1", "web1"}) {
		t.Errorf("plan = %+v", p)
	}
	if len(f.nix) != 1 || !strings.HasPrefix(f.nix[0], "flake update nixpkgs --flake git+file://") {
		t.Errorf("nix ran %q", f.nix)
	}
	done, err := f.update(p, true)
	if err != nil || !done.Pushed {
		t.Fatalf("done = %+v, err = %v", done, err)
	}
	if got := f.git("show", "--format=%s", "--name-only", "HEAD"); got != "flake.lock: update nixpkgs\n\nflake.lock" {
		t.Errorf("commit = %q", got)
	}
	if got := f.gitIn(f.origin, "rev-parse", "main"); got != done.Commit {
		t.Errorf("origin is at %s, want %s", got, done.Commit)
	}
	if got := f.git("status", "--porcelain"); got != "M flake.nix\nA  staged" {
		t.Errorf("status = %q", got)
	}
}

func TestUpdateWithoutPush(t *testing.T) {
	f := newUpdateFixture(t)
	f.git("commit", "-q", "--allow-empty", "-m", "unpushed")
	p, err := f.plan(UpdateOptions{NoPush: true})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := f.update(p, true); err != nil || done.Pushed {
		t.Errorf("done = %+v, err = %v", done, err)
	}
}

func TestUpdateLocalFlakeWithoutRemote(t *testing.T) {
	f := newUpdateFixture(t)
	f.local = true
	f.git("remote", "remove", "origin")
	p, err := f.plan(UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := f.update(p, true); err != nil || done.Pushed || f.lock() != newLock {
		t.Errorf("done = %+v, err = %v", done, err)
	}
}

func TestUpdateRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(f *updateFixture)
		opts  UpdateOptions
		code  string
	}{
		"changed lock":  {func(f *updateFixture) { f.write("flake.lock", newLock) }, UpdateOptions{}, "dirty"},
		"unpushed":      {func(f *updateFixture) { f.git("commit", "-q", "--allow-empty", "-m", "x") }, UpdateOptions{}, "ahead"},
		"detached":      {func(f *updateFixture) { f.git("checkout", "-q", "--detach") }, UpdateOptions{}, "branch"},
		"no upstream":   {func(f *updateFixture) { f.git("checkout", "-qb", "topic") }, UpdateOptions{}, "upstream"},
		"unknown input": {func(*updateFixture) {}, UpdateOptions{Inputs: []string{"nixpkg"}}, "usage"},
		"broken host":   {func(f *updateFixture) { f.broken = "web1" }, UpdateOptions{}, "check"},
		"behind": {func(f *updateFixture) {
			f.git("commit", "-q", "--allow-empty", "-m", "theirs")
			f.git("push", "-q")
			f.git("reset", "-q", "--hard", "HEAD^")
		}, UpdateOptions{}, "behind"},
		"another branch": {func(f *updateFixture) {
			f.git("checkout", "-qb", "topic")
			f.git("commit", "-q", "--allow-empty", "-m", "x")
			f.git("push", "-qu", "origin", "topic")
		}, UpdateOptions{}, "mismatch"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newUpdateFixture(t)
			c.setup(f)
			_, err := f.plan(c.opts)
			wantCode(t, err, c.code)
		})
	}
}

func TestUpdateNoCheckSkipsBrokenHost(t *testing.T) {
	f := newUpdateFixture(t)
	f.broken = "web1"
	if p, err := f.plan(UpdateOptions{NoCheck: true}); err != nil || len(p.Checked) != 0 {
		t.Errorf("plan = %+v, err = %v", p, err)
	}
}

func TestUpdateRefusesWhenCheckoutMoved(t *testing.T) {
	f := newUpdateFixture(t)
	p, err := f.plan(UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.git("commit", "-q", "--allow-empty", "-m", "x")
	_, err = f.update(p, true)
	wantCode(t, err, "moved")
}

func TestUpdateFailedCommitRestoresLock(t *testing.T) {
	f := newUpdateFixture(t)
	p, err := f.plan(UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(f.dir, ".git", "hooks", "pre-commit")
	os.MkdirAll(filepath.Dir(hook), 0o755)
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = f.update(p, true)
	wantCode(t, err, "commit")
	if s := f.git("status", "--porcelain"); s != "" || f.lock() != oldLock {
		t.Errorf("status = %q, lock = %s", s, f.lock())
	}
}

func TestUpdateFailedPushKeepsCommit(t *testing.T) {
	f := newUpdateFixture(t)
	p, err := f.plan(UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.origin); err != nil {
		t.Fatal(err)
	}
	done, err := f.update(p, true)
	wantCode(t, err, "push")
	if done.Commit == "" || done.Commit != f.git("rev-parse", "HEAD") {
		t.Errorf("done = %+v", done)
	}
}
