package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/ryanmwright/careen/internal/actions"
	"github.com/ryanmwright/careen/internal/format"
)

// updateState is the flake.lock update: the list of inputs to pick from,
// then the plan being made.
type updateState struct {
	inputs   []actions.LockedInput
	idx      int
	marks    []string // inputs to update; none means all
	progress []string
	// ch is the running plan's messages; one from another channel belongs
	// to a plan that was given up.
	ch     chan tea.Msg
	cancel context.CancelFunc
}

type (
	updateProgressMsg struct {
		ch   chan tea.Msg
		line string
	}
	updatePlanMsg struct {
		ch   chan tea.Msg
		plan *actions.UpdatePlan
		err  error
	}
)

// openUpdate lists the flake's inputs to pick from.
func (m Model) openUpdate() (tea.Model, tea.Cmd) {
	inputs, err := m.be.LockedInputs()
	if err != nil {
		m.setFlash("update: "+err.Error(), true)
		return m, nil
	}
	m.mode, m.update = modeUpdate, updateState{inputs: inputs}
	return m, nil
}

func (m Model) updateKey(k string) (tea.Model, tea.Cmd) {
	u := &m.update
	switch k {
	case "esc", "q", "U":
		m.mode = modeNormal
	case "up", "k":
		u.idx = max(u.idx-1, 0)
	case "down", "j":
		u.idx = max(min(u.idx+1, len(u.inputs)-1), 0)
	case "space":
		if len(u.inputs) == 0 {
			return m, nil
		}
		name := u.inputs[u.idx].Name
		if i := slices.Index(u.marks, name); i >= 0 {
			u.marks = slices.Delete(slices.Clone(u.marks), i, i+1)
		} else {
			u.marks = append(slices.Clone(u.marks), name)
		}
	case "enter":
		return m.planUpdate()
	}
	return m, nil
}

// planUpdate makes the new lock in the background, showing its progress in
// the confirm dialog.
func (m Model) planUpdate() (tea.Model, tea.Cmd) {
	inputs := m.update.marks
	only := inputs
	if len(only) == 0 {
		only = []string{"all inputs"}
	}
	ctx, cancel := context.WithCancel(m.ctx)
	ch := make(chan tea.Msg, 64)
	m.update.ch, m.update.cancel, m.update.progress = ch, cancel, nil
	m.mode, m.confirm = modeConfirm, confirmation{kind: actUpdate, only: only, planning: true}
	send := func(msg tea.Msg) {
		select {
		case ch <- msg:
		case <-ctx.Done():
		}
	}
	be := m.be
	go func() {
		defer close(ch)
		p, err := be.PlanUpdate(ctx, inputs, func(host, _, msg string) {
			if host != "" {
				msg = host + " " + msg
			}
			send(updateProgressMsg{ch, msg})
		})
		send(updatePlanMsg{ch, p, err})
	}()
	return m, wait(ch)
}

// stopUpdatePlan gives up a plan still being made.
func (m *Model) stopUpdatePlan() {
	if m.update.cancel != nil {
		m.update.cancel()
	}
	m.update.ch, m.update.cancel = nil, nil
}

// updateUpdate handles the messages of this file; ok reports whether msg
// was one of them.
func (m Model) updateUpdate(msg tea.Msg) (Model, tea.Cmd, bool) {
	switch msg := msg.(type) {
	case updateProgressMsg:
		if msg.ch != m.update.ch {
			return m, nil, true
		}
		m.update.progress = append(m.update.progress, msg.line)
		return m, wait(msg.ch), true
	case updatePlanMsg:
		if msg.ch == m.update.ch {
			m.confirm.planning = false
			m.confirm.upPlan, m.confirm.err = msg.plan, msg.err
			m.stopUpdatePlan()
		}
		return m, nil, true
	}
	return m, nil, false
}

func (m Model) updateView() []string {
	u := m.update
	what := "all inputs"
	if len(u.marks) > 0 {
		what = strings.Join(u.marks, ", ")
	}
	title := styleSection.Render("UPDATE flake.lock") + "  " + what
	width := 0
	for _, in := range u.inputs {
		width = max(width, len(in.Name))
	}
	var body []string
	for i, in := range u.inputs {
		mark := " "
		if slices.Contains(u.marks, in.Name) {
			mark = "x"
		}
		line := fmt.Sprintf("[%s] %-*s  %-14s", mark, width, in.Name, &in.Pin)
		if t := in.Pin.LastModified; !t.IsZero() {
			line += "  " + format.Ago(&t, m.now())
		}
		if i == u.idx {
			line = styleSelected.Render(line)
		}
		body = append(body, line)
	}
	// Keep the cursor on screen.
	m.extra.scroll = max(u.idx-max(m.height-3, 1)+1, 0)
	return m.window(body, title, "space pick   enter update "+map[bool]string{true: "all", false: "picked"}[len(u.marks) == 0]+"   esc back")
}

// updatePlanningLines is the end of the progress while planning.
func (m Model) updatePlanningLines() []string {
	lines := m.update.progress
	if n := 6; len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return append(slices.Clone(lines), styleFaint.Render("nothing is changed until you confirm; evaluating every host can take minutes"), styleKey.Render("esc")+" cancel")
}

// updatePlanLines is the plan and its keys; room is how many lines it may
// take.
func updatePlanLines(p *actions.UpdatePlan, room int) []string {
	lines := []string{styleSection.Render("UPDATE flake.lock") + "  on " + p.Branch}
	if len(p.Changes) == 0 {
		return append(lines, "", "nothing to update: already at the latest version", styleKey.Render("esc")+" close")
	}
	show := p.Changes
	if n := max(room-6, 3); len(show) > n {
		show = show[:n]
	}
	for _, c := range show {
		lines = append(lines, "  "+c.String())
	}
	if n := len(p.Changes) - len(show); n > 0 {
		lines = append(lines, styleFaint.Render(fmt.Sprintf("  and %d more", n)))
	}
	lines = append(lines, styleOK.Render(fmt.Sprintf("all %d host(s) evaluate with it", len(p.Checked))), "")
	if p.PushTo == "" {
		return append(lines, styleKey.Render("y")+" commit   "+styleKey.Render("esc")+" cancel")
	}
	return append(lines, styleKey.Render("y")+" commit and push to "+p.PushTo+"   "+styleKey.Render("c")+" only commit   "+styleKey.Render("esc")+" cancel")
}

func updateSummary(d actions.UpdateDone) string {
	s := fmt.Sprintf("flake.lock updated in %s", format.Short(d.Commit))
	if d.Pushed {
		return s + " and pushed; mark hosts and press d to deploy it"
	}
	return s + "; not pushed"
}
