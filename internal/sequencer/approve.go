package sequencer

import (
	"context"
	"crypto/rand"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "tandem/gen"
	"tandem/internal/workspace"
)

const (
	// A DynamoDB item holds 400 KB; this leaves room for keys and the envelope.
	// shortcut: larger write sets are refused; store them in S3 if that is ever needed.
	maxEntryBytes = 350_000
	maxChanges    = 1000
	approvalTTL   = 10 * time.Minute
	maxPending    = 1000
	runTimeout    = 5 * time.Second
)

// Runner executes a program in the sandbox and returns its untrusted output.
type Runner interface {
	Run(ctx context.Context, program, input string) (string, error)
}

// proposal is a pending approval, bound to a user, a program and a diff. It
// lives only in memory: losing it on restart just means approving again.
type proposal struct {
	user, program, programHash, diffHash string
	expires                              time.Time
}

// moved means the program's diff on current state is not the approved one.
type moved struct{ changes []*pb.Change }

func (*moved) Error() string { return "the diff changed" }

// evaluate runs the program on state and returns the diff. It does not change state.
func (s *Sequencer) evaluate(ctx context.Context, program string, state workspace.State) ([]*pb.Change, error) {
	input, err := state.Input()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	output, err := s.runner.Run(ctx, program, input)
	if err != nil {
		return nil, err
	}
	next, err := workspace.Decode(output, state)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	changes := workspace.Diff(state, next)
	return changes, checkSize(changes)
}

func checkSize(changes []*pb.Change) error {
	if len(changes) > maxChanges || proto.Size(&pb.Entry{Changes: changes}) > maxEntryBytes {
		return status.Error(codes.FailedPrecondition, "the change is too large to commit at once")
	}
	return nil
}

// remember stores a pending approval and describes it. A user has at most one. Callers hold mu.
func (s *Sequencer) remember(user, program string, changes []*pb.Change) (*pb.Proposal, error) {
	for id, p := range s.proposals {
		if p.user == user || time.Now().After(p.expires) {
			delete(s.proposals, id)
		}
	}
	if len(s.proposals) >= maxPending {
		return nil, status.Error(codes.ResourceExhausted, "too many pending approvals")
	}
	id := rand.Text()
	p := &proposal{user, program, workspace.Hash(program), workspace.DiffHash(changes), time.Now().Add(approvalTTL)}
	s.proposals[id] = p
	return &pb.Proposal{Id: id, Program: program, ProgramHash: p.programHash, DiffHash: p.diffHash,
		Changes: changes, BaseSeq: s.head()}, nil
}

// Propose previews a program. It runs outside the lock; the commit runs it again.
func (s *Sequencer) Propose(ctx context.Context, req *pb.ProposeRequest) (*pb.Proposal, error) {
	if err := validUser(req.User); err != nil {
		return nil, err
	}
	s.mu.Lock()
	state, base := s.state.Clone(), s.head()
	s.mu.Unlock()

	changes, err := s.evaluate(ctx, req.Program, state)
	if err != nil {
		return nil, err
	}
	if len(changes) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "the program changes nothing")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.remember(req.User, req.Program, changes)
	if p != nil {
		p.BaseSeq = base
	}
	return p, err
}

// Approve runs the program again on current state and commits only if the diff
// is exactly the approved one. The proposal ID is the transaction ID, so an
// approval commits at most once and a retry reports the first commit.
func (s *Sequencer) Approve(ctx context.Context, req *pb.ApproveRequest) (*pb.ApproveResponse, error) {
	if err := validUser(req.User); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.sync(ctx); err != nil {
		return nil, status.Errorf(codes.Unavailable, "commit log: %v", err)
	}

	txID := "commit:" + req.ProposalId
	committed := func(e *pb.Entry) (*pb.ApproveResponse, error) {
		if e.User != req.User {
			return nil, status.Error(codes.PermissionDenied, "not your approval")
		}
		delete(s.proposals, req.ProposalId)
		return &pb.ApproveResponse{Result: &pb.ApproveResponse_CommittedSeq{CommittedSeq: e.Seq}}, nil
	}
	if e, ok := s.byTx[txID]; ok {
		return committed(e)
	}
	p, ok := s.proposals[req.ProposalId]
	if !ok || time.Now().After(p.expires) {
		return nil, status.Error(codes.NotFound, "that approval is no longer pending; ask again")
	}
	if p.user != req.User {
		return nil, status.Error(codes.PermissionDenied, "not your approval")
	}
	if p.programHash != req.ProgramHash || p.diffHash != req.DiffHash {
		return nil, status.Error(codes.FailedPrecondition, "approval does not match what was proposed")
	}

	e, err := s.commit(ctx, txID, func() (*pb.Entry, error) {
		changes, err := s.evaluate(ctx, p.program, s.state)
		if err != nil {
			return nil, err
		}
		if workspace.DiffHash(changes) != p.diffHash {
			return nil, &moved{changes}
		}
		return &pb.Entry{User: p.user, Kind: "program", Changes: changes, ProgramHash: p.programHash}, nil
	})
	var m *moved
	if errors.As(err, &m) {
		delete(s.proposals, req.ProposalId)
		next := &pb.Proposal{Program: p.program, ProgramHash: p.programHash, BaseSeq: s.head()}
		if len(m.changes) > 0 {
			if next, err = s.remember(p.user, p.program, m.changes); err != nil {
				return nil, err
			}
		}
		return &pb.ApproveResponse{Result: &pb.ApproveResponse_Changed{Changed: next}}, nil
	}
	if err != nil {
		return nil, err
	}
	return committed(e)
}
