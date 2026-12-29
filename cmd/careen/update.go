package main

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/ryanmwright/careen/internal/actions"
	"github.com/ryanmwright/careen/internal/contract"
	"github.com/ryanmwright/careen/internal/execx"
	"github.com/ryanmwright/careen/internal/repo"
)

func newUpdateCmd(g *globalFlags) *cobra.Command {
	var (
		planOnly, yes bool
		opts          actions.UpdateOptions
	)
	cmd := &cobra.Command{
		Use:   "update [input...]",
		Short: "Update flake.lock, then commit and push it",
		Long: "Update the flake's inputs (all of them, or the ones named), check that every\n" +
			"host still evaluates, show what changed and, once confirmed, commit flake.lock\n" +
			"in the checkout (--repo) and push it. Nothing else is committed, and the\n" +
			"checkout isn't touched before you confirm. Hosts change when you deploy.",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			em := newEmitter(g, out)
			progress := func(host, step, msg string) { em.Progress(host, step, "%s", msg) }
			if planOnly {
				g.schema, g.onError = actions.UpdatePlanSchema, nil
				if g.json {
					progress = func(string, string, string) {}
				}
			}
			if len(g.only)+len(g.except)+len(g.tags) > 0 {
				return contract.Usage("update changes the whole flake; --only, --except and --tag don't apply")
			}
			dir, err := repo.Find(g.repo)
			if err != nil {
				return contract.Usage("%v", err)
			}
			opts.Inputs = args
			plan, err := actions.PlanUpdate(ctx, execx.Run, dir, g.flake, opts, progress)
			if err != nil {
				return err
			}
			if planOnly && g.json {
				return contract.WriteJSON(out, plan)
			}
			if !g.json {
				printUpdatePlan(out, plan)
			}
			if planOnly {
				return nil
			}
			if len(plan.Changes) == 0 {
				em.Done(actions.UpdateDone{Changes: plan.Changes})
				return nil
			}
			question := "Commit flake.lock on " + plan.Branch
			if plan.PushTo != "" {
				question += " and push it to " + plan.PushTo
			}
			if err := confirm(em, yes, question+"?"); err != nil {
				return err
			}
			done, err := actions.Update(ctx, em, execx.Run, plan, true)
			if err == nil && !g.json {
				fmt.Fprintf(out, "\nflake.lock updated in %.12s; careen deploy brings hosts to it\n", done.Commit)
				if !done.Pushed {
					fmt.Fprintln(out, "The commit isn't pushed.")
				}
			}
			return err
		},
	}
	f := cmd.Flags()
	f.BoolVar(&opts.NoPush, "no-push", false, "commit without pushing")
	f.BoolVar(&opts.NoCheck, "no-check", false, "don't check that every host evaluates with the new lock")
	f.IntVar(&opts.Parallel, "parallel", 4, "hosts to evaluate at once")
	f.BoolVar(&planOnly, "plan", false, "show what would change and stop")
	f.BoolVar(&yes, "yes", false, "don't ask for confirmation")
	return cmd
}

func printUpdatePlan(w io.Writer, p *actions.UpdatePlan) {
	if len(p.Changes) == 0 {
		fmt.Fprintln(w, "Nothing to update: every input is already at its latest version.")
		return
	}
	fmt.Fprintf(w, "\nflake.lock in %s:\n", p.Repo)
	for _, c := range p.Changes {
		fmt.Fprintf(w, "  %s\n", c)
	}
	if n := len(p.Checked); n > 0 {
		fmt.Fprintf(w, "All %d host(s) evaluate with it.\n", n)
	} else {
		fmt.Fprintln(w, "The hosts weren't checked with it.")
	}
}
