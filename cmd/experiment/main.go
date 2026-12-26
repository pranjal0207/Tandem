// Command experiment compares two ways for a model to make a bulk change while
// people keep editing: writing a program that is re-run at commit, or reading
// and updating records with batch tools.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"

	pb "tandem/gen"
	"tandem/internal/commitlog"
	"tandem/internal/model"
	"tandem/internal/sandbox"
	"tandem/internal/sequencer"
	"tandem/internal/workspace"
)

type proposer interface {
	// program returns a transform(records) program.
	program(ctx context.Context, t task) (string, model.Usage, int, error)
	// updates returns the writes chosen by reading state; old is the value read.
	updates(ctx context.Context, t task, state workspace.State) ([]*pb.Change, model.Usage, int, error)
}

// tally is one arm's results.
type tally struct {
	trials, correct, staleTrials, staleCells int
	reasked, needless, missed, failed, calls int
	usage                                    model.Usage
}

func (t *tally) count(u model.Usage, calls int) { t.usage.Add(u); t.calls += calls }

// score records one finished trial. needed says whether the humans' edits
// changed what the bulk change should write, so a second look was called for.
func (t *tally) score(t_ task, final, after workspace.State, stale int, reasked, needed bool) {
	if len(workspace.Diff(final, t_.oracle(after))) == 0 || closeEnough(final, t_.oracle(after)) {
		t.correct++
	}
	if stale > 0 {
		t.staleTrials++
		t.staleCells += stale
	}
	switch {
	case reasked && needed:
		t.reasked++
	case reasked:
		t.reasked++
		t.needless++
	case needed:
		t.missed++
	}
}

type runner struct{}

func (runner) Run(ctx context.Context, program, input string) (string, error) {
	return sandbox.Run(ctx, program, input)
}

func stateOf(s *sequencer.Sequencer) workspace.State {
	ch, cancel := s.Subscribe()
	defer cancel()
	out := workspace.State{}
	for _, r := range (<-ch).Records {
		row := workspace.Row{}
		for k, v := range r.Values {
			row[k] = v.AsInterface()
		}
		out[r.Id] = row
	}
	return out
}

// staleWrites counts writes that replace a value the approver was not shown.
func staleWrites(current workspace.State, changes []*pb.Change) (n int) {
	for _, c := range changes {
		if current[c.RecordId][c.Field] != c.Old.AsInterface() {
			n++
		}
	}
	return
}

func write(state workspace.State, changes []*pb.Change) workspace.State {
	out := state.Clone()
	out.Apply(changes)
	return out
}

// codeArm goes through the real sequencer and sandbox.
func codeArm(ctx context.Context, p proposer, t task, edits []*pb.EditRequest, out *tally) error {
	seq, err := sequencer.New(ctx, &commitlog.Memory{}, runner{})
	if err != nil {
		return err
	}
	before := stateOf(seq)
	program, usage, calls, err := p.program(ctx, t)
	out.count(usage, calls)
	if err != nil {
		return err
	}
	proposal, err := seq.Propose(ctx, &pb.ProposeRequest{User: "approver", Program: program})
	if err != nil {
		return err
	}
	for _, e := range edits {
		if _, err := seq.Edit(ctx, e); err != nil {
			return fmt.Errorf("injecting an edit: %w", err)
		}
	}
	after := stateOf(seq)
	approve := func(p *pb.Proposal) (*pb.ApproveResponse, error) {
		return seq.Approve(ctx, &pb.ApproveRequest{User: "approver", ProposalId: p.Id,
			ProgramHash: p.ProgramHash, DiffHash: p.DiffHash})
	}
	res, err := approve(proposal)
	if err != nil {
		return err
	}
	seen, reasked := proposal.Changes, false
	if next := res.GetChanged(); next != nil {
		reasked, seen = true, next.Changes
		if len(seen) > 0 { // nobody edits during the second look
			if res, err = approve(next); err != nil || res.GetCommittedSeq() == 0 {
				return fmt.Errorf("second approval: %v %w", res, err)
			}
		}
	}
	// after is the state the commit replaced, so this measures stale writes rather than assuming none.
	out.score(t, stateOf(seq), after, staleWrites(after, seen), reasked, needsReview(t, before, after))
	return nil
}

// toolArms applies one batch-tool proposal two ways: blind writes, and writes
// that abort if any written cell changed (then the model starts again).
func toolArms(ctx context.Context, p proposer, t task, edits []*pb.EditRequest, blind, checked *tally) error {
	before := workspace.State{}
	before.Apply(workspace.Seed())
	changes, usage, calls, err := p.updates(ctx, t, before)
	blind.count(usage, calls)
	checked.count(usage, calls)
	if err != nil {
		blind.failed++
		checked.failed++
		return err
	}
	after := before.Clone()
	for _, e := range edits {
		after[e.RecordId][e.Field] = e.Value.AsInterface()
	}
	needed := needsReview(t, before, after)
	stale := staleWrites(after, changes)
	blind.score(t, write(after, changes), after, stale, false, needed)

	if stale == 0 {
		checked.score(t, write(after, changes), after, 0, false, needed)
		return nil
	}
	again, usage, calls, err := p.updates(ctx, t, after)
	checked.count(usage, calls)
	if err != nil {
		checked.failed++
		return err
	}
	checked.score(t, write(after, again), after, 0, true, needed)
	return nil
}

func run(ctx context.Context, p proposer, trials, edits int, seed uint64) (code, blind, checked tally) {
	for ti, t := range tasks {
		for trial := range trials {
			// The same edits for every arm.
			injected := humanEdits(rand.New(rand.NewPCG(seed, uint64(ti*100000+trial))), t, edits)
			code.trials++
			blind.trials++
			checked.trials++
			if err := codeArm(ctx, p, t, injected, &code); err != nil {
				code.failed++
				log.Printf("%s trial %d, code: %v", t.name, trial, err)
			}
			if err := toolArms(ctx, p, t, injected, &blind, &checked); err != nil {
				log.Printf("%s trial %d, tools: %v", t.name, trial, err)
			}
		}
	}
	return
}

func report(code, blind, checked tally) string {
	out := "| arm | correct final state | trials with a stale overwrite (cells) | asked to re-approve | needlessly | should have asked, did not | failed | model calls | input tokens | output tokens |\n" +
		"|---|---|---|---|---|---|---|---|---|---|\n"
	for _, a := range []struct {
		name string
		t    tally
	}{{"program, re-run at commit", code}, {"batch tools, blind apply", blind}, {"batch tools, old-value check", checked}} {
		out += fmt.Sprintf("| %s | %d/%d | %d (%d) | %d | %d | %d | %d | %d | %d | %d |\n", a.name, a.t.correct, a.t.trials,
			a.t.staleTrials, a.t.staleCells, a.t.reasked, a.t.needless, a.t.missed, a.t.failed, a.t.calls, a.t.usage.Input, a.t.usage.Output)
	}
	return out + "\nThe two batch-tool rows share their first proposal, so its calls and tokens appear in both.\n"
}

func main() {
	trials := flag.Int("trials", 20, "trials per task")
	edits := flag.Int("edits", 2, "human edits injected while each change waits for approval")
	seed := flag.Uint64("seed", 1, "seed for the injected edits")
	forceScripted := flag.Bool("scripted", false, "use the scripted proposer even if a key is set")
	flag.Parse()

	var p proposer = scripted{}
	name := "SCRIPTED, not a model. Every proposal is correct by construction, so this compares commit rules only."
	if claude, ok := model.New().(*model.Claude); ok && !*forceScripted {
		p, name = claudeProposer{claude}, claude.Name()
	}
	sandbox.Warm()
	fmt.Fprintf(os.Stderr, "running %d tasks x %d trials\n", len(tasks), *trials)
	code, blind, checked := run(context.Background(), p, *trials, *edits, *seed)
	fmt.Printf("Proposer: %s\n%d tasks x %d trials, %d human edits during each approval, seed %d.\n\n%s",
		name, len(tasks), *trials, *edits, *seed, report(code, blind, checked))
}
