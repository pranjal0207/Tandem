package sequencer

// Randomized simulation: human edits, approvals, retries, restarts and a faulty
// log, in a random order. The invariant is checked from the log alone, against
// what each approver was actually shown.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "tandem/gen"
	"tandem/internal/commitlog"
	"tandem/internal/workspace"
)

var (
	seeds       = flag.Int("sim.seeds", 40, "number of random schedules")
	dynamoSeeds = flag.Int("sim.dynamoseeds", 10, "how many of them also run against DynamoDB Local")
)

const steps = 150

var programs = []string{
	totals,
	`function transform(rs) {
		for (const r of rs) if (r.category === "hardware") r.price = Math.round(r.price * 110) / 100
		return rs
	}`,
	`function transform(rs) {
		for (const r of rs) r.status = r.qty < r.reorder_level ? "reorder" : "ok"
		return rs
	}`,
	`function transform(rs) {
		const top = {}
		for (const r of rs) if (!top[r.category] || r.price > top[r.category].price) top[r.category] = r
		for (const r of rs) r.status = top[r.category] === r ? "flagship" : "ok"
		return rs
	}`,
}

// chaos is a log that fails in the ways a remote one can.
type chaos struct {
	inner commitlog.Log
	rng   *rand.Rand
	late  []*pb.Entry // writes reported as failed that have not landed yet
	calm  bool
	hits  map[string]int
}

// settle lands some late writes, if their sequence number is still free.
func (c *chaos) settle() {
	if len(c.late) > 0 && c.rng.IntN(2) == 0 {
		if c.inner.Append(context.Background(), c.late[0]) == nil {
			c.hits["late write landed"]++
		}
		c.late = c.late[1:]
	}
}

func (c *chaos) Read(ctx context.Context, after int64) ([]*pb.Entry, error) {
	c.settle()
	if !c.calm && c.rng.IntN(20) == 0 {
		c.hits["read failed"]++
		return nil, errors.New("log unreachable")
	}
	return c.inner.Read(ctx, after)
}

func (c *chaos) Append(ctx context.Context, e *pb.Entry) error {
	c.settle()
	if c.calm {
		return c.inner.Append(ctx, e)
	}
	switch c.rng.IntN(16) {
	case 0:
		c.hits["write failed"]++
		return errors.New("write failed")
	case 1:
		if err := c.inner.Append(ctx, e); err != nil {
			return err
		}
		c.hits["response lost"]++
		return errors.New("response lost")
	case 2:
		c.late = append(c.late, proto.Clone(e).(*pb.Entry))
		return errors.New("timed out")
	case 3, 4:
		// Another writer takes this sequence number after the sequencer has
		// already re-run the program.
		entries, _ := c.inner.Read(ctx, 0)
		state := replay(entries)
		id, field, value := randomEdit(c.rng)
		c.inner.Append(ctx, &pb.Entry{Seq: int64(len(entries)) + 1, TxId: fmt.Sprintf("other:%d", len(entries)),
			User: "other", Kind: "edit", Changes: []*pb.Change{workspace.NewChange(id, field, state[id][field], value)}})
		c.hits["other writer got in first"]++
	}
	return c.inner.Append(ctx, e)
}

func replay(entries []*pb.Entry) workspace.State {
	s := workspace.State{}
	for _, e := range entries {
		s.Apply(e.Changes)
	}
	return s
}

// randomEdit picks from a few records and values, so edits often hit what a program reads or writes.
func randomEdit(rng *rand.Rand) (record, field string, value any) {
	record = fmt.Sprintf("p%02d", 1+rng.IntN(5))
	switch field = []string{"name", "category", "price", "qty", "total", "status"}[rng.IntN(6)]; field {
	case "name":
		value = fmt.Sprint("n", rng.IntN(3))
	case "category":
		value = []string{"hardware", "software"}[rng.IntN(2)]
	case "status":
		value = []string{"ok", "reorder", "flagship"}[rng.IntN(3)]
	default:
		value = float64(rng.IntN(60))
	}
	return
}

// shown is what one approval request put in front of its user.
type shown struct {
	user     string
	proposal *pb.Proposal
}

func TestSimulation(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		simulate(t, *seeds, func() commitlog.Log { return &commitlog.Memory{} })
	})
	t.Run("dynamo", func(t *testing.T) {
		endpoint := os.Getenv("DYNAMODB_ENDPOINT")
		if endpoint == "" {
			t.Skip("DYNAMODB_ENDPOINT unset")
		}
		simulate(t, min(*seeds, *dynamoSeeds), func() commitlog.Log { return dynamoLog(t, endpoint) })
	})
}

// simulate runs random schedules, each on its own empty log.
func simulate(t *testing.T, schedules int, empty func() commitlog.Log) {
	totalHits := map[string]int{}
	for seed := range schedules {
		rng := rand.New(rand.NewPCG(uint64(seed), 1))
		log := &chaos{inner: empty(), rng: rng, calm: true, hits: totalHits}
		s := newSequencer(t, log)
		log.calm = false

		var approvals []shown
		var sent []*pb.EditRequest
		claimed := map[string]int64{} // approvals the sequencer said it committed
		users := []string{"ann", "bob", "cyn"}

		for step := range steps {
			fail := func(format string, args ...any) {
				t.Helper()
				t.Fatalf("seed %d step %d: "+format, append([]any{seed, step}, args...)...)
			}
			switch n := rng.IntN(100); {
			case n < 30: // human edit, sometimes a retry of an earlier one
				var req *pb.EditRequest
				if len(sent) > 0 && rng.IntN(5) == 0 {
					req = sent[rng.IntN(len(sent))]
					totalHits["edit retried"]++
				} else {
					id, field, value := randomEdit(rng)
					req = edit(fmt.Sprint(seed, "-", step), id, field, value)
					req.User = users[rng.IntN(len(users))]
					sent = append(sent, req)
				}
				s.Edit(ctx, req) // may fail on an injected fault; the log is what counts
			case n < 55:
				user := users[rng.IntN(len(users))]
				p, err := s.Propose(ctx, &pb.ProposeRequest{User: user, Program: programs[rng.IntN(len(programs))]})
				if err == nil {
					approvals = append(approvals, shown{user, p})
				} else if !strings.Contains(err.Error(), "changes nothing") {
					fail("propose: %v", err)
				}
			case n < 95:
				if len(approvals) == 0 {
					continue
				}
				// Mostly recent ones; older ones are stale, used or superseded.
				i := len(approvals) - 1 - rng.IntN(min(len(approvals), 4))
				a := approvals[i]
				req := approval(a.proposal, a.user)
				forged, used := false, false
				switch rng.IntN(20) {
				case 0:
					req.User = "eve"
				case 1:
					// No faults here, so "already committed" can't change under us.
					forged, req.DiffHash, log.calm = true, workspace.Hash("forged"), true
					if err := s.sync(ctx); err != nil {
						fail("sync: %v", err)
					}
					_, used = s.byTx["commit:"+a.proposal.Id]
				}
				res, err := s.Approve(ctx, req)
				log.calm = false
				if err != nil {
					continue
				}
				// A committed approval may be asked about again; that writes nothing.
				if req.User != a.user || (forged && !used) {
					fail("a wrong approval was accepted: %v", req)
				}
				if seq := res.GetCommittedSeq(); seq > 0 {
					if prior, ok := claimed[a.proposal.Id]; ok {
						totalHits["approval retried after commit"]++
						if prior != seq {
							fail("one approval committed at %d and %d", prior, seq)
						}
					}
					claimed[a.proposal.Id] = seq
				} else if next := res.GetChanged(); next.Id != "" {
					totalHits["asked to approve again"]++
					approvals = append(approvals, shown{a.user, next})
				}
			default:
				log.calm = true
				s = newSequencer(t, log) // restart: memory and pending approvals are gone
				log.calm = false
				totalHits["restart"]++
			}
		}

		log.calm = true
		entries, err := log.inner.Read(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		checkInvariant(t, seed, entries, approvals, claimed, totalHits)

		final := newSequencer(t, log)
		if err := s.sync(ctx); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(final.snapshot(), s.snapshot()) {
			t.Fatalf("seed %d: replay differs from the live sequencer", seed)
		}
	}
	t.Logf("%d schedules of %d steps: %v", schedules, steps, totalHits)
	// A schedule that never reaches these paths would prove nothing.
	for _, path := range []string{"committed program", "asked to approve again", "response lost", "late write landed",
		"other writer got in first", "restart", "approval retried after commit"} {
		if totalHits[path] == 0 {
			t.Errorf("never exercised: %s", path)
		}
	}
}

// checkInvariant: no commit changes a value the approver did not see.
func checkInvariant(t *testing.T, seed int, entries []*pb.Entry, approvals []shown, claimed map[string]int64, hits map[string]int) {
	t.Helper()
	byID := map[string]shown{}
	for _, a := range approvals {
		byID[a.proposal.Id] = a
	}
	state, txs := workspace.State{}, map[string]bool{}
	for _, e := range entries {
		if txs[e.TxId] {
			t.Fatalf("seed %d: tx %s applied twice", seed, e.TxId)
		}
		txs[e.TxId] = true
		if e.Kind != "seed" {
			for _, c := range e.Changes {
				if got := state[c.RecordId][c.Field]; got != c.Old.AsInterface() {
					t.Fatalf("seed %d seq %d: overwrote %v but the log entry says %v", seed, e.Seq, got, c.Old.AsInterface())
				}
			}
		}
		if e.Kind == "program" {
			a, ok := byID[strings.TrimPrefix(e.TxId, "commit:")]
			if !ok {
				t.Fatalf("seed %d seq %d: a commit nobody was shown", seed, e.Seq)
			}
			want := &pb.Entry{Changes: a.proposal.Changes}
			if !proto.Equal(&pb.Entry{Changes: e.Changes}, want) || e.User != a.user || e.ProgramHash != a.proposal.ProgramHash {
				t.Fatalf("seed %d seq %d: committed\n%v\nbut %s approved\n%v", seed, e.Seq, e.Changes, a.user, a.proposal.Changes)
			}
			hits["committed program"]++
		}
		state.Apply(e.Changes)
	}
	for id, seq := range claimed {
		if seq > int64(len(entries)) || entries[seq-1].TxId != "commit:"+id {
			t.Fatalf("seed %d: told the user %s committed at %d, but it is not there", seed, id, seq)
		}
	}
}
