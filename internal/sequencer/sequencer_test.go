package sequencer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	pb "tandem/gen"
	"tandem/internal/commitlog"
	"tandem/internal/sandbox"
)

var ctx = context.Background()

type runnerFunc func(context.Context, string, string) (string, error)

func (f runnerFunc) Run(ctx context.Context, program, input string) (string, error) {
	return f(ctx, program, input)
}

// Compiling the module takes seconds under -race; do it outside any deadline.
func init() { sandbox.Warm() }

// runner is the real sandbox, without the gRPC hop.
var runner = runnerFunc(sandbox.Run)

func edit(txID, record, field string, v any) *pb.EditRequest {
	value, _ := structpb.NewValue(v)
	return &pb.EditRequest{User: "ann", TxId: txID, RecordId: record, Field: field, Value: value}
}

// lossy writes, then reports failure, as a dropped response would.
type lossy struct {
	commitlog.Log
	lose bool
}

func (l *lossy) Append(ctx context.Context, e *pb.Entry) error {
	err := l.Log.Append(ctx, e)
	if l.lose && err == nil {
		l.lose = false
		return errors.New("response lost")
	}
	return err
}

// dynamoLog returns an empty log in DynamoDB Local.
func dynamoLog(t *testing.T, endpoint string) commitlog.Log {
	t.Helper()
	d, err := commitlog.NewDynamo(ctx, endpoint, "tandem-test", fmt.Sprintf("test-%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// logs returns an in-memory log and, when DYNAMODB_ENDPOINT is set, DynamoDB Local.
func logs(t *testing.T) map[string]commitlog.Log {
	out := map[string]commitlog.Log{"memory": &commitlog.Memory{}}
	if endpoint := os.Getenv("DYNAMODB_ENDPOINT"); endpoint != "" {
		out["dynamo"] = dynamoLog(t, endpoint)
	} else {
		t.Log("DYNAMODB_ENDPOINT unset: DynamoDB not tested")
	}
	return out
}

func TestEditsReplayAndDedup(t *testing.T) {
	for name, store := range logs(t) {
		t.Run(name, func(t *testing.T) {
			faulty := &lossy{Log: store}
			s, err := New(ctx, faulty, runner)
			if err != nil {
				t.Fatal(err)
			}
			faulty.lose = true
			first, err := s.Edit(ctx, edit("t1", "p01", "qty", 7.0))
			if err != nil || first.Seq != 2 {
				t.Fatalf("lost response: seq %v err %v", first, err)
			}
			again, err := s.Edit(ctx, edit("t1", "p01", "qty", 7.0))
			if err != nil || again.Seq != 2 || s.head() != 2 {
				t.Fatalf("retry applied twice: %v head %d err %v", again, s.head(), err)
			}
			if _, err := s.Edit(ctx, edit("t1", "p01", "qty", 8.0)); err == nil {
				t.Fatal("reused tx_id with another value was accepted")
			}
			for _, bad := range []*pb.EditRequest{
				edit("t2", "p01", "qty", "seven"), edit("t3", "p01", "nope", 1.0),
				edit("t4", "p99", "qty", 1.0), {User: "a:b", TxId: "t5"},
			} {
				if _, err := s.Edit(ctx, bad); err == nil {
					t.Fatalf("accepted %v", bad)
				}
			}

			// A second writer on the same log forces a conflict, then a retry.
			other, err := New(ctx, store, runner)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := other.Edit(ctx, edit("o1", "p02", "qty", 3.0)); err != nil {
				t.Fatal(err)
			}
			if r, err := s.Edit(ctx, edit("t6", "p02", "qty", 4.0)); err != nil || r.Seq != 4 {
				t.Fatalf("after conflict: %v %v", r, err)
			}
			if got := s.entries[3].Changes[0].Old.AsInterface(); got != 3.0 {
				t.Fatalf("old value %v was not re-read after the conflict", got)
			}

			restarted, err := New(ctx, store, runner)
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(restarted.snapshot(), s.snapshot()) {
				t.Fatal("replay differs from live state")
			}
		})
	}
}

func TestSubscribeKeepsOnlyNewest(t *testing.T) {
	s, err := New(ctx, &commitlog.Memory{}, runner)
	if err != nil {
		t.Fatal(err)
	}
	ch, cancel := s.Subscribe()
	defer cancel()
	for i := range 3 { // nobody is reading: the writer must not block
		if _, err := s.Edit(ctx, edit(fmt.Sprint(i), "p01", "qty", float64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if snap := <-ch; snap.Seq != 4 {
		t.Fatalf("got seq %d, want 4", snap.Seq)
	}
}
