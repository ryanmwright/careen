package actions

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/ryanmwright/careen/internal/contract"
	"github.com/ryanmwright/careen/internal/execx"
	"github.com/ryanmwright/careen/internal/flakelock"
	"github.com/ryanmwright/careen/internal/inventory"
)

const UpdatePlanSchema = "careen.update.plan/v1"

const lockFile = "flake.lock"

type UpdateOptions struct {
	Inputs   []string // only these; empty means all
	NoPush   bool     // only commit
	NoCheck  bool     // don't evaluate the hosts with the new lock
	Parallel int      // hosts to evaluate at once
}

// UpdatePlan is a new flake.lock, not yet written to the checkout; its JSON
// form is careen.update.plan/v1.
type UpdatePlan struct {
	contract.Header
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	// Head is the commit the update was made from and goes on top of.
	Head string `json:"head"`
	// PushTo is where the commit will be pushed, e.g. "origin main"; empty
	// if it will only be committed.
	PushTo  string             `json:"pushTo,omitempty"`
	Changes []flakelock.Change `json:"changes"`
	// Checked is the hosts that evaluate with the new lock.
	Checked []string `json:"checked"`

	inputs       []string
	lock         []byte
	remote       string
	remoteBranch string // a full ref
}

// LockedInput is one of the flake's own inputs and what it's locked to.
type LockedInput struct {
	Name string
	Pin  flakelock.Pin
}

// LockedInputs is the flake's own inputs in the checkout at dir, by name.
// Inputs of inputs are left out.
func LockedInputs(dir string) ([]LockedInput, error) {
	b, err := os.ReadFile(filepath.Join(dir, lockFile))
	if err != nil {
		return nil, contract.Precondition("lock", "%v", err)
	}
	pins, err := flakelock.Parse(b)
	if err != nil {
		return nil, contract.Failed("lock", "%v", err)
	}
	var out []LockedInput
	for _, n := range ownInputs(pins) {
		out = append(out, LockedInput{n, pins[n]})
	}
	return out, nil
}

func ownInputs(pins map[string]flakelock.Pin) []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(pins)), func(n string) bool { return strings.Contains(n, "/") })
}

// UpdateDone is what Update did.
type UpdateDone struct {
	Commit  string             `json:"commit"`
	Pushed  bool               `json:"pushed"`
	Changes []flakelock.Change `json:"changes"`
}

// checkout runs git in the flake's checkout.
type checkout struct {
	dir string
	run execx.Runner
}

func (c checkout) git(ctx context.Context, args ...string) (string, error) {
	out, err := c.run(ctx, "git", append([]string{"-C", c.dir}, args...)...)
	return strings.TrimSpace(string(out)), err
}

// lockUnchanged fails if flake.lock has changes that aren't committed,
// which an update would mix with its own.
func (c checkout) lockUnchanged(ctx context.Context) error {
	out, err := c.git(ctx, "status", "--porcelain", "--", lockFile)
	if err != nil {
		return contract.Failed("repo", "%v", err)
	}
	if out != "" {
		return contract.Precondition("dirty", "%s in %s has uncommitted changes; commit or discard them first", lockFile, c.dir)
	}
	return nil
}

// PlanUpdate updates the lock of the flake committed in the checkout at dir
// and evaluates the fleet with it. It works on the commit and a temporary
// lock, so the checkout's files stay as they are and uncommitted changes in
// them play no part. It refuses a checkout whose next commit wouldn't be
// what the flake at ref, the one careen deploys, moves to. progress is
// called from several goroutines, one call at a time.
func PlanUpdate(ctx context.Context, run execx.Runner, dir, ref string, o UpdateOptions, progress func(host, step, msg string)) (*UpdatePlan, error) {
	c := checkout{dir, run}
	p := &UpdatePlan{Header: contract.NewHeader(UpdatePlanSchema), Repo: dir, Changes: []flakelock.Change{}, Checked: []string{}, inputs: o.Inputs}
	if !exists(filepath.Join(dir, ".git")) {
		return nil, contract.Precondition("repo", "%s isn't a git checkout", dir)
	}
	if err := c.lockUnchanged(ctx); err != nil {
		return nil, err
	}
	progress("", "fetch", "comparing the checkout with the flake careen deploys")
	if err := p.position(ctx, c, ref, o.NoPush); err != nil {
		return nil, err
	}

	old, err := c.git(ctx, "show", p.Head+":"+lockFile)
	if err != nil {
		return nil, contract.Precondition("lock", "%s has no committed %s; run nix flake lock and commit it first", dir, lockFile)
	}
	from, err := flakelock.Parse([]byte(old))
	if err != nil {
		return nil, contract.Failed("lock", "%v", err)
	}
	for _, in := range o.Inputs {
		// Nix only warns about these.
		if _, ok := from[in]; !ok {
			return nil, contract.Usage("the flake has no locked input %q (known: %s)", in, strings.Join(ownInputs(from), ", "))
		}
	}

	tmp, err := os.MkdirTemp("", "careen-update-")
	if err != nil {
		return nil, contract.Failed("lock", "%v", err)
	}
	defer os.RemoveAll(tmp)
	newLock := filepath.Join(tmp, lockFile)
	flake := (&url.URL{Scheme: "git+file", Path: dir, RawQuery: "rev=" + p.Head}).String()

	progress("", "lock", "updating "+orAll(o.Inputs))
	args := append([]string{"flake", "update"}, o.Inputs...)
	if _, err := run(ctx, "nix", append(args, "--flake", flake, "--output-lock-file", newLock)...); err != nil {
		return nil, contract.Failed("lock", "updating the inputs: %v", err)
	}
	if p.lock, err = os.ReadFile(newLock); err != nil {
		return nil, contract.Failed("lock", "%v", err)
	}
	to, err := flakelock.Parse(p.lock)
	if err != nil {
		return nil, contract.Failed("lock", "%v", err)
	}
	p.Changes = flakelock.Diff(from, to)
	if len(p.Changes) == 0 || o.NoCheck {
		return p, nil
	}
	p.Checked, err = checkLock(ctx, run, flake, newLock, o.Parallel, progress)
	return p, err
}

func orAll(inputs []string) string {
	if len(inputs) == 0 {
		return "all inputs"
	}
	return strings.Join(inputs, ", ")
}

// position fills in the branch, its head and where to push it. It checks
// that the checkout holds nothing the push would send along, that it isn't
// behind, and that ref follows the branch.
func (p *UpdatePlan) position(ctx context.Context, c checkout, ref string, noPush bool) error {
	var err error
	if p.Branch, err = c.git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD"); err != nil {
		return contract.Precondition("branch", "%s isn't on a branch", c.dir)
	}
	if p.Head, err = c.git(ctx, "rev-parse", "HEAD"); err != nil {
		return contract.Failed("repo", "%v", err)
	}
	flake, err := inventory.Resolve(ctx, c.run, ref, true)
	if err != nil {
		return err
	}
	base := p.Head // what ref should be at
	remote, _ := c.git(ctx, "config", "branch."+p.Branch+".remote")
	merge, _ := c.git(ctx, "config", "branch."+p.Branch+".merge")
	hasUpstream := remote != "" && merge != ""
	switch {
	case !hasUpstream && flake.Remote:
		return contract.Precondition("upstream", "branch %s in %s has no upstream, so an update there wouldn't reach %s", p.Branch, c.dir, ref)
	case hasUpstream && (flake.Remote || !noPush):
		if _, err := c.git(ctx, "fetch", "--quiet", remote, merge); err != nil {
			return contract.Failed("fetch", "fetching %s: %v", remote, err)
		}
		upstream, err := c.git(ctx, "rev-parse", "@{upstream}")
		if err != nil {
			return contract.Failed("fetch", "%v", err)
		}
		counts, err := c.git(ctx, "rev-list", "--left-right", "--count", upstream+"..."+p.Head)
		if err != nil {
			return contract.Failed("fetch", "%v", err)
		}
		var behind, ahead int
		if _, err := fmt.Sscan(counts, &behind, &ahead); err != nil {
			return contract.Failed("fetch", "reading %q from git rev-list: %v", counts, err)
		}
		if behind > 0 {
			return contract.Precondition("behind", "branch %s in %s lacks %d commit(s) of its upstream; pull first", p.Branch, c.dir, behind)
		}
		if ahead > 0 && !noPush {
			return contract.Precondition("ahead", "branch %s in %s has %d unpushed commit(s), which would be pushed along; push them first", p.Branch, c.dir, ahead)
		}
		if !noPush {
			p.remote, p.remoteBranch = remote, merge
			p.PushTo = remote + " " + strings.TrimPrefix(merge, "refs/heads/")
		}
		if flake.Remote {
			base = upstream
		}
	}
	if flake.Revision != base {
		at := "at no commit"
		if flake.Revision != "" {
			at = fmt.Sprintf("at %.12s", flake.Revision)
		}
		return contract.Precondition("mismatch", "careen deploys %s, which is %s, but branch %s in %s is at %.12s; use a checkout of the branch careen deploys", ref, at, p.Branch, c.dir, base)
	}
	return nil
}

// checkLock evaluates every host of the fleet with the new lock, and fails
// naming the ones that don't evaluate.
func checkLock(ctx context.Context, run execx.Runner, flake, lock string, parallel int, progress func(host, step, msg string)) ([]string, error) {
	withLock := []string{"--reference-lock-file", lock, "--no-write-lock-file"}
	progress("", "check", "evaluating the fleet with the new lock")
	out, err := run(ctx, "nix", append([]string{"eval", "--json", flake + "#fleet"}, withLock...)...)
	if err != nil {
		return nil, contract.Failed("check", "the fleet doesn't evaluate with the new lock: %v", err)
	}
	var fleet map[string]json.RawMessage
	if err := json.Unmarshal(out, &fleet); err != nil {
		return nil, contract.Failed("check", "parsing the fleet: %v", err)
	}
	hosts := slices.Sorted(maps.Keys(fleet))
	errs := make([]error, len(hosts))
	sem := make(chan struct{}, max(parallel, 1))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			if errs[i] = ctx.Err(); errs[i] != nil {
				return
			}
			_, errs[i] = run(ctx, "nix", append([]string{"eval", "--raw", flake + "#nixosConfigurations." + h + ".config.system.build.toplevel.drvPath"}, withLock...)...)
			msg := "evaluates"
			if errs[i] != nil {
				msg = "doesn't evaluate"
			}
			mu.Lock()
			defer mu.Unlock()
			progress(h, "check", msg)
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var failed []string
	for i, err := range errs {
		if err != nil {
			failed = append(failed, hosts[i]+": "+err.Error())
		}
	}
	if len(failed) > 0 {
		return nil, contract.Failed("check", "%d of %d host(s) don't evaluate with the new lock, so nothing was changed (careen update --no-check skips this check): %s", len(failed), len(hosts), strings.Join(failed, "; "))
	}
	return hosts, nil
}

// message is the commit message: the inputs asked for, then every change.
func (p *UpdatePlan) message() string {
	subject := lockFile + ": update"
	if len(p.inputs) > 0 {
		subject += " " + strings.Join(p.inputs, ", ")
	}
	lines := []string{subject, ""}
	for _, c := range p.Changes {
		lines = append(lines, "- "+c.String())
	}
	return strings.Join(lines, "\n")
}

// Update commits the plan's lock, and only that file, and pushes the commit
// if push is set and the plan has somewhere to push to. If the commit fails
// the old flake.lock is put back; if the push fails the commit stays.
func Update(ctx context.Context, em *contract.Emitter, run execx.Runner, p *UpdatePlan, push bool) (UpdateDone, error) {
	c := checkout{p.Repo, run}
	done := UpdateDone{Changes: p.Changes}
	if len(p.Changes) == 0 {
		return done, contract.Precondition("unchanged", "every input is already at its latest version")
	}
	em.Started("update", p)
	// The plan may have waited for an answer while the checkout moved on.
	if err := c.lockUnchanged(ctx); err != nil {
		return done, err
	}
	branch, _ := c.git(ctx, "symbolic-ref", "--quiet", "--short", "HEAD")
	head, err := c.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return done, contract.Failed("repo", "%v", err)
	}
	if head != p.Head || branch != p.Branch {
		return done, contract.Precondition("moved", "%s has moved since the update was planned; plan it again", p.Repo)
	}

	path := filepath.Join(p.Repo, lockFile)
	old, err := os.ReadFile(path)
	if err != nil {
		return done, contract.Failed("commit", "%v", err)
	}
	restore := func(err error) error {
		if werr := os.WriteFile(path, old, 0o644); werr != nil {
			return contract.Failed("commit", "%v; putting the old %s back failed too: %v", err, lockFile, werr)
		}
		return contract.Failed("commit", "committing %s, which is back as it was: %v", lockFile, err)
	}
	if err := os.WriteFile(path, p.lock, 0o644); err != nil {
		return done, restore(err)
	}
	// --only leaves out whatever else is staged.
	if _, err := c.git(ctx, "commit", "--quiet", "--only", "-m", p.message(), "--", lockFile); err != nil {
		return done, restore(err)
	}
	if done.Commit, err = c.git(ctx, "rev-parse", "HEAD"); err != nil {
		return done, contract.Failed("commit", "%v", err)
	}
	em.Progress("", "commit", "committed %s as %.12s", lockFile, done.Commit)

	if push && p.PushTo != "" {
		em.Progress("", "push", "pushing to %s", p.PushTo)
		if _, err := c.git(ctx, "push", "--quiet", p.remote, done.Commit+":"+p.remoteBranch); err != nil {
			return done, contract.Failed("push", "committed %.12s in %s, but pushing it to %s failed, so push it yourself: %v", done.Commit, p.Repo, p.PushTo, err)
		}
		done.Pushed = true
	}
	em.Done(done)
	return done, nil
}
