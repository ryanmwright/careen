package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ryanmwright/careen/internal/actions"
	"github.com/ryanmwright/careen/internal/contract"
	"github.com/ryanmwright/careen/internal/flakelock"
)

func (f *fakeBackend) LockedInputs() ([]actions.LockedInput, error) {
	return []actions.LockedInput{
		{Name: "home", Pin: flakelock.Pin{Revision: "1111111111"}},
		{Name: "nixpkgs", Pin: flakelock.Pin{Revision: "2222222222", LastModified: time.Now().Add(-72 * time.Hour)}},
	}, nil
}

func (f *fakeBackend) PlanUpdate(ctx context.Context, inputs []string, progress func(host, step, msg string)) (*actions.UpdatePlan, error) {
	f.mu.Lock()
	f.updates = append(f.updates, "plan "+strings.Join(inputs, ","))
	p := f.upPlan
	f.mu.Unlock()
	progress("app1", "check", "evaluates")
	if p == nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return p, nil
}

func (f *fakeBackend) Update(_ context.Context, _ *actions.UpdatePlan, push bool, _ func(contract.Event)) (actions.UpdateDone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !push {
		f.updates = append(f.updates, "commit")
		return actions.UpdateDone{Commit: "abcdef123456"}, nil
	}
	f.updates = append(f.updates, "push")
	return actions.UpdateDone{Commit: "abcdef123456"}, errors.New("push rejected")
}

func (f *fakeBackend) didUpdate() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.updates)
}

func updatePlan() *actions.UpdatePlan {
	return &actions.UpdatePlan{Branch: "main", PushTo: "origin main", Checked: []string{"app1"},
		Changes: []flakelock.Change{{Input: "nixpkgs", From: &flakelock.Pin{Revision: "2222222222"}, To: &flakelock.Pin{Revision: "3333333333"}}}}
}

func TestUpdatePicksInputs(t *testing.T) {
	be := newFake()
	be.upPlan = updatePlan()
	m := press(t, loaded(t, be), "U")
	if s := screen(m); !strings.Contains(s, "all inputs") || !strings.Contains(s, "[ ] nixpkgs") {
		t.Fatalf("picker:\n%s", s)
	}
	m = settle(t, press(t, m, "down", "space", "enter"))
	if s := screen(m); !strings.Contains(s, "nixpkgs: 2222222 → 3333333") || !strings.Contains(s, "push to origin main") {
		t.Fatalf("dialog:\n%s", s)
	}
	m = settle(t, press(t, m, "c"))
	if got := be.didUpdate(); !slices.Equal(got, []string{"plan nixpkgs", "commit"}) {
		t.Errorf("did %q", got)
	}
	if !strings.Contains(m.flash, "not pushed") || m.running {
		t.Errorf("flash = %q, running = %v", m.flash, m.running)
	}
}

func TestUpdateAllReportsPushFailure(t *testing.T) {
	be := newFake()
	be.upPlan = updatePlan()
	m := settle(t, press(t, loaded(t, be), "U", "enter"))
	m = settle(t, press(t, m, "y"))
	if got := be.didUpdate(); !slices.Equal(got, []string{"plan ", "push"}) {
		t.Errorf("did %q", got)
	}
	if !m.flashErr || !strings.Contains(m.flash, "push rejected") {
		t.Errorf("flash = %q", m.flash)
	}
}

func TestUpdateNothingToDo(t *testing.T) {
	be := newFake()
	be.upPlan = &actions.UpdatePlan{Branch: "main"}
	m := settle(t, press(t, loaded(t, be), "U", "enter"))
	m = press(t, m, "y", "c")
	if m.running || len(be.didUpdate()) != 1 {
		t.Errorf("ran an empty update: %q", be.didUpdate())
	}
}

// Giving up a plan cancels it, and what it still sends changes nothing.
func TestUpdatePlanCancel(t *testing.T) {
	be := newFake()
	m := press(t, loaded(t, be), "U", "enter")
	if s := screen(m); !strings.Contains(s, "app1 evaluates") {
		t.Fatalf("planning:\n%s", s)
	}
	old := m.update.ch
	m = settle(t, press(t, m, "esc"))
	if m.mode != modeNormal {
		t.Fatalf("mode = %v", m.mode)
	}
	m = press(t, m, "d")
	m = run(t, m, updatePlanMsg{old, nil, errors.New("cancelled")})
	if m.confirm.kind != actDeploy || m.confirm.err != nil {
		t.Errorf("a late plan changed the deploy dialog: %v", m.confirm.err)
	}
}
