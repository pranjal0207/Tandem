// Package sequencer is the single writer of the commit log. One mutex covers
// every write, including the program re-run at commit, so nothing can change
// between "the diff still matches" and the append.
package sequencer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "tandem/gen"
	"tandem/internal/commitlog"
	"tandem/internal/workspace"
)

const (
	historyLen     = 20
	historyChanges = 20
)

type Sequencer struct {
	pb.UnimplementedSequencerServer
	log    commitlog.Log
	runner Runner

	mu        sync.Mutex
	state     workspace.State
	entries   []*pb.Entry // the whole log; entries[i].Seq == i+1
	byTx      map[string]*pb.Entry
	subs      map[chan *pb.Snapshot]struct{}
	proposals map[string]*proposal
}

// New replays the log, seeding an empty one.
func New(ctx context.Context, log commitlog.Log, runner Runner) (*Sequencer, error) {
	s := &Sequencer{
		log:       log,
		runner:    runner,
		proposals: map[string]*proposal{},
		state:     workspace.State{},
		byTx:      map[string]*pb.Entry{},
		subs:      map[chan *pb.Snapshot]struct{}{},
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.sync(ctx); err != nil {
		return nil, err
	}
	_, err := s.commit(ctx, "seed", func() (*pb.Entry, error) {
		return &pb.Entry{User: "system", Kind: "seed", Changes: workspace.Seed()}, nil
	})
	return s, err
}

func (s *Sequencer) head() int64 { return int64(len(s.entries)) }

// apply folds a durable entry into memory. Callers hold mu.
func (s *Sequencer) apply(e *pb.Entry) {
	s.entries = append(s.entries, e)
	s.byTx[e.TxId] = e
	s.state.Apply(e.Changes)
}

// sync applies whatever the log holds beyond memory.
func (s *Sequencer) sync(ctx context.Context) error {
	entries, err := s.log.Read(ctx, s.head())
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Seq != s.head()+1 {
			return fmt.Errorf("log gap: got seq %d after %d", e.Seq, s.head())
		}
		s.apply(e)
	}
	if len(entries) > 0 {
		s.publish()
	}
	return nil
}

// commit appends the entry build returns, exactly once per txID. After any
// append error it reads the log, because the write may have landed, and calls
// build again on the current state. Callers hold mu.
func (s *Sequencer) commit(ctx context.Context, txID string, build func() (*pb.Entry, error)) (*pb.Entry, error) {
	// A caller hanging up must not abort a write halfway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var lastErr error
	for range 3 {
		if done, ok := s.byTx[txID]; ok {
			return done, nil
		}
		e, err := build()
		if err != nil {
			return nil, err
		}
		e.Seq, e.TxId, e.UnixMs = s.head()+1, txID, time.Now().UnixMilli()
		if lastErr = s.log.Append(ctx, e); lastErr == nil {
			s.apply(e)
			s.publish()
			return e, nil
		}
		if err := s.sync(ctx); err != nil {
			return nil, status.Errorf(codes.Unavailable, "commit log: %v", err)
		}
	}
	if done, ok := s.byTx[txID]; ok {
		return done, nil
	}
	return nil, status.Errorf(codes.Unavailable, "commit log: %v", lastErr)
}

// snapshot builds an immutable view. Callers hold mu.
func (s *Sequencer) snapshot() *pb.Snapshot {
	snap := &pb.Snapshot{Seq: s.head(), Records: s.state.Records()}
	for _, f := range workspace.Fields {
		snap.Fields = append(snap.Fields, &pb.Field{Name: f.Name, Type: f.Type, Description: f.Description})
	}
	for i := len(s.entries) - 1; i >= 0 && len(snap.History) < historyLen; i-- {
		e := s.entries[i]
		if len(e.Changes) > historyChanges {
			e = proto.Clone(e).(*pb.Entry)
			e.Omitted = int32(len(e.Changes) - historyChanges)
			e.Changes = e.Changes[:historyChanges]
		}
		snap.History = append(snap.History, e)
	}
	return snap
}

// publish hands every watcher the newest snapshot, dropping an unread older one,
// so a slow watcher never blocks the writer. Callers hold mu.
// shortcut: still builds a whole snapshot per change in memory, though Watch sends only the new
// entries; publish just a sequence number if building it ever shows up.
func (s *Sequencer) publish() {
	if len(s.subs) == 0 {
		return
	}
	snap := s.snapshot()
	for ch := range s.subs {
		select {
		case <-ch:
		default:
		}
		ch <- snap
	}
}

// Subscribe returns a channel holding the current snapshot and then every newer one.
func (s *Sequencer) Subscribe() (<-chan *pb.Snapshot, func()) {
	ch := make(chan *pb.Snapshot, 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subs[ch] = struct{}{}
	ch <- s.snapshot()
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.subs, ch)
	}
}

// since copies the entries after seq from up to seq to. Entries never change once appended.
func (s *Sequencer) since(from, to int64) []*pb.Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.entries[from:to])
}

// Watch sends the workspace once, then what was committed since the last message.
// A slow watcher skips snapshots but no entries.
func (s *Sequencer) Watch(_ *pb.WatchRequest, stream pb.Sequencer_WatchServer) error {
	ch, cancel := s.Subscribe()
	defer cancel()
	var sent int64 // the log is seeded, so a sent snapshot is never at 0
	for {
		select {
		case snap := <-ch:
			update := &pb.Update{Snapshot: snap}
			if sent > 0 {
				update = &pb.Update{Entries: s.since(sent, snap.Seq)}
			}
			sent = snap.Seq
			if err := stream.Send(update); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return nil
		}
	}
}

// validUser keeps ':' out of names, so one user's tx IDs can't collide with another's.
func validUser(u string) error {
	if u == "" || len(u) > 64 || strings.Contains(u, ":") {
		return status.Error(codes.InvalidArgument, "bad user")
	}
	return nil
}

// Edit is a human's single-cell write. The last writer wins.
func (s *Sequencer) Edit(ctx context.Context, req *pb.EditRequest) (*pb.EditResponse, error) {
	if err := validUser(req.User); err != nil {
		return nil, err
	}
	if req.TxId == "" || len(req.TxId) > 64 {
		return nil, status.Error(codes.InvalidArgument, "bad tx_id")
	}
	value := req.Value.AsInterface()
	if err := workspace.Check(req.Field, value); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.commit(ctx, "edit:"+req.User+":"+req.TxId, func() (*pb.Entry, error) {
		row, ok := s.state[req.RecordId]
		if !ok {
			return nil, status.Error(codes.NotFound, "no such record")
		}
		return &pb.Entry{User: req.User, Kind: "edit", Changes: []*pb.Change{
			workspace.NewChange(req.RecordId, req.Field, row[req.Field], value),
		}}, nil
	})
	if err != nil {
		return nil, err
	}
	if c := e.Changes[0]; c.RecordId != req.RecordId || c.Field != req.Field || c.New.AsInterface() != value {
		return nil, status.Error(codes.AlreadyExists, "tx_id was already used for a different edit")
	}
	return &pb.EditResponse{Seq: e.Seq}, nil
}
