package sequencer

import (
	"fmt"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "tandem/gen"
	"tandem/internal/remote"
	"tandem/internal/rpc"
	"tandem/internal/workspace"
)

// serve starts a gRPC server on a free port and returns a connection to it.
func serve(t *testing.T, server *grpc.Server, token string) *grpc.ClientConn {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(lis)
	t.Cleanup(server.Stop)
	conn, err := rpc.Dial(lis.Addr().String(), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// Many clients at once, over the same gRPC hops as the services use, against
// every log there is. The simulation takes one step at a time; this does not.
func TestConcurrentClients(t *testing.T) {
	const clients, steps = 8, 40
	runnerServer := grpc.NewServer()
	pb.RegisterRunnerServer(runnerServer, remote.NewServer(4))
	sandboxed := remote.Runner{Client: pb.NewRunnerClient(serve(t, runnerServer, ""))}

	for name, store := range logs(t) {
		t.Run(name, func(t *testing.T) {
			s, err := New(ctx, store, sandboxed)
			if err != nil {
				t.Fatal(err)
			}
			server := rpc.Server("token")
			pb.RegisterSequencerServer(server, s)
			client := pb.NewSequencerClient(serve(t, server, "token"))

			watch, err := client.Watch(ctx, &pb.WatchRequest{})
			if err != nil {
				t.Fatal(err)
			}
			first, err := watch.Recv()
			if err != nil || first.Snapshot == nil {
				t.Fatalf("first message: %v %v", first, err)
			}

			var mu sync.Mutex // guards the three below
			var approvals []shown
			claimed, hits := map[string]int64{}, map[string]int{}

			var wg sync.WaitGroup
			for c := range clients {
				wg.Go(func() {
					rng := rand.New(rand.NewPCG(uint64(c), 2))
					user := fmt.Sprint("user", c%4) // two clients per user, so they also race each other
					for step := range steps {
						switch n := rng.IntN(100); {
						case n < 30:
							id, field, value := randomEdit(rng)
							req := edit(fmt.Sprint(c, "-", step), id, field, value)
							req.User = user
							if _, err := client.Edit(ctx, req); err != nil {
								t.Errorf("edit: %v", err)
							}
						case n < 55:
							p, err := client.Propose(ctx, &pb.ProposeRequest{User: user, Program: programs[rng.IntN(len(programs))]})
							if err == nil {
								mu.Lock()
								approvals = append(approvals, shown{user, p})
								mu.Unlock()
							} else if !strings.Contains(err.Error(), "changes nothing") {
								t.Errorf("propose: %v", err)
							}
						default:
							var p *pb.Proposal
							mu.Lock()
							for _, a := range approvals {
								if a.user == user {
									p = a.proposal // the newest one
								}
							}
							mu.Unlock()
							if p == nil {
								continue
							}
							res, err := client.Approve(ctx, approval(p, user))
							if status.Code(err) == codes.NotFound {
								continue // superseded by the other client of this user
							}
							if err != nil {
								t.Errorf("approve: %v", err)
								continue
							}
							mu.Lock()
							if seq := res.GetCommittedSeq(); seq > 0 {
								if prior, ok := claimed[p.Id]; ok && prior != seq {
									t.Errorf("one approval committed at %d and %d", prior, seq)
								}
								claimed[p.Id] = seq
							} else if next := res.GetChanged(); next.Id != "" {
								hits["asked to approve again"]++
								approvals = append(approvals, shown{user, next})
							}
							mu.Unlock()
						}
					}
				})
			}
			wg.Wait()

			entries, err := store.Read(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			checkInvariant(t, 0, entries, approvals, claimed, hits)
			if hits["committed program"] == 0 || hits["asked to approve again"] == 0 {
				t.Fatalf("a path was never exercised: %v", hits)
			}

			// The watcher's snapshot plus every delta must give the same table.
			table := workspace.State{}
			for _, r := range first.Snapshot.Records {
				table[r.Id] = workspace.Row{}
				for field, v := range r.Values {
					table[r.Id][field] = v.AsInterface()
				}
			}
			for seq := first.Snapshot.Seq; seq < int64(len(entries)); {
				u, err := watch.Recv()
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range u.Entries {
					if e.Seq != seq+1 || !proto.Equal(e, entries[seq]) {
						t.Fatalf("watcher got entry %d after %d", e.Seq, seq)
					}
					seq = e.Seq
					table.Apply(e.Changes)
				}
			}
			if d := workspace.Diff(table, replay(entries)); len(d) != 0 {
				t.Fatalf("watcher's table differs from the log: %v", d)
			}
			t.Logf("%d log entries: %v", len(entries), hits)
		})
	}
}
