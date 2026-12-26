// Package commitlog stores the workspace's append-only log.
package commitlog

import (
	"context"
	"errors"
	"sync"

	"google.golang.org/protobuf/proto"

	pb "tandem/gen"
)

// ErrConflict means the sequence number is already taken.
var ErrConflict = errors.New("sequence number taken")

type Log interface {
	// Append writes e only if e.Seq is free. Any error may still mean the
	// entry was written; the caller must Read to find out.
	Append(ctx context.Context, e *pb.Entry) error
	// Read returns every entry with seq > after, in order.
	Read(ctx context.Context, after int64) ([]*pb.Entry, error)
}

// Memory is the in-process Log used by tests and the experiment.
type Memory struct {
	mu      sync.Mutex
	entries []*pb.Entry
}

func (m *Memory) Append(_ context.Context, e *pb.Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.Seq != int64(len(m.entries))+1 {
		return ErrConflict
	}
	m.entries = append(m.entries, proto.Clone(e).(*pb.Entry))
	return nil
}

func (m *Memory) Read(_ context.Context, after int64) ([]*pb.Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*pb.Entry
	for _, e := range m.entries[min(after, int64(len(m.entries))):] {
		out = append(out, proto.Clone(e).(*pb.Entry))
	}
	return out, nil
}
