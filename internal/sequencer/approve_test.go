package sequencer

import (
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "tandem/gen"
	"tandem/internal/commitlog"
	"tandem/internal/workspace"
)

const totals = `function transform(records) {
	for (const r of records) r.total = r.qty * r.price
	return records
}`

func approval(p *pb.Proposal, user string) *pb.ApproveRequest {
	return &pb.ApproveRequest{User: user, ProposalId: p.Id, ProgramHash: p.ProgramHash, DiffHash: p.DiffHash}
}

func propose(t *testing.T, s *Sequencer, program string) *pb.Proposal {
	t.Helper()
	p, err := s.Propose(ctx, &pb.ProposeRequest{User: "ann", Program: program})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func newSequencer(t *testing.T, store commitlog.Log) *Sequencer {
	t.Helper()
	s, err := New(ctx, store, runner)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestApproveCommitsOnceAndOnlyWhatWasSeen(t *testing.T) {
	for name, store := range logs(t) {
		t.Run(name, func(t *testing.T) {
			faulty := &lossy{Log: store}
			s := newSequencer(t, faulty)
			p := propose(t, s, totals)
			if s.head() != 1 {
				t.Fatal("a preview wrote to the log")
			}

			// Only the user who was shown the diff, with the same hashes.
			if _, err := s.Approve(ctx, approval(p, "bob")); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("other user: %v", err)
			}
			for _, bad := range []*pb.ApproveRequest{
				{User: "ann", ProposalId: p.Id, ProgramHash: p.ProgramHash, DiffHash: "x"},
				{User: "ann", ProposalId: p.Id, ProgramHash: "x", DiffHash: p.DiffHash},
				{User: "ann", ProposalId: "x", ProgramHash: p.ProgramHash, DiffHash: p.DiffHash},
			} {
				if _, err := s.Approve(ctx, bad); err == nil {
					t.Fatalf("accepted %v", bad)
				}
			}

			faulty.lose = true // the append lands but reports failure
			for range 3 {
				res, err := s.Approve(ctx, approval(p, "ann"))
				if err != nil || res.GetCommittedSeq() != 2 {
					t.Fatalf("commit: %v %v", res, err)
				}
			}
			if s.head() != 2 {
				t.Fatalf("committed %d times", s.head()-1)
			}
			if _, err := s.Approve(ctx, approval(p, "bob")); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("other user after commit: %v", err)
			}
			// A restarted sequencer still knows the approval was used.
			res, err := newSequencer(t, store).Approve(ctx, approval(p, "ann"))
			if err != nil || res.GetCommittedSeq() != 2 {
				t.Fatalf("retry after restart: %v %v", res, err)
			}
		})
	}
}

func TestConcurrentEditAsksAgain(t *testing.T) {
	for name, change := range map[string]struct {
		field string
		value any
	}{
		"input of a written field": {"qty", 100.0},
		"written field itself":     {"total", 5.0},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSequencer(t, &commitlog.Memory{})
			p := propose(t, s, totals)
			if _, err := s.Edit(ctx, edit("e", "p02", change.field, change.value)); err != nil {
				t.Fatal(err)
			}
			res, err := s.Approve(ctx, approval(p, "ann"))
			if err != nil || res.GetChanged() == nil || s.head() != 2 {
				t.Fatalf("committed a stale diff: %v %v", res, err)
			}
			next := res.GetChanged()
			if next.DiffHash == p.DiffHash {
				t.Fatal("same diff")
			}
			// The old approval is dead; the new one commits.
			if _, err := s.Approve(ctx, approval(p, "ann")); status.Code(err) != codes.NotFound {
				t.Fatalf("old approval: %v", err)
			}
			res, err = s.Approve(ctx, approval(next, "ann"))
			if err != nil || res.GetCommittedSeq() != 3 {
				t.Fatalf("second approval: %v %v", res, err)
			}
		})
	}
}

func TestUnrelatedEditStillCommits(t *testing.T) {
	s := newSequencer(t, &commitlog.Memory{})
	p := propose(t, s, totals)
	if _, err := s.Edit(ctx, edit("e", "p02", "name", "Renamed")); err != nil {
		t.Fatal(err)
	}
	res, err := s.Approve(ctx, approval(p, "ann"))
	if err != nil || res.GetCommittedSeq() != 3 || s.state["p02"]["name"] != "Renamed" {
		t.Fatalf("%v %v", res, err)
	}
}

func TestSomeoneElseAlreadyDidIt(t *testing.T) {
	s := newSequencer(t, &commitlog.Memory{})
	p := propose(t, s, `function transform(rs) { rs[0].status = "flagship"; return rs }`)
	if _, err := s.Edit(ctx, edit("e", "p01", "status", "flagship")); err != nil {
		t.Fatal(err)
	}
	res, err := s.Approve(ctx, approval(p, "ann"))
	if err != nil || res.GetChanged() == nil || len(res.GetChanged().Changes) != 0 || s.head() != 2 {
		t.Fatalf("%v %v", res, err)
	}
}

func TestBadOutputIsRefused(t *testing.T) {
	s := newSequencer(t, &commitlog.Memory{})
	for name, body := range map[string]string{
		"not records":     `return 1`,
		"removed":         `return records.slice(1)`,
		"added":           `return [...records, records[0]]`,
		"duplicated":      `records[1] = records[0]; return records`,
		"new id":          `records[0].id = "p99"; return records`,
		"new field":       `records[0].secret = 1; return records`,
		"dropped field":   `delete records[0].qty; return records`,
		"swapped field":   `delete records[0].qty; records[0].x = 1; return records`,
		"wrong type":      `records[0].qty = "many"; return records`,
		"NaN to null":     `records[0].qty = 0 / 0; return records`,
		"nested":          `records[0].name = {a: 1}; return records`,
		"long string":     `records[0].name = "x".repeat(201); return records`,
		"changes nothing": `return records`,
	} {
		program := "function transform(records) {" + body + "}"
		p, err := s.Propose(ctx, &pb.ProposeRequest{User: "ann", Program: program})
		if status.Code(err) != codes.FailedPrecondition {
			t.Errorf("%s: %v %v", name, p, err)
		}
	}
}

func TestSizeCap(t *testing.T) {
	big := make([]*pb.Change, 900)
	for i := range big {
		big[i] = workspace.NewChange("p01", "name", strings.Repeat("a", 200), strings.Repeat("b", 200))
	}
	if checkSize(big) == nil || checkSize(big[:10]) != nil {
		t.Fatal("size cap not enforced")
	}
}
