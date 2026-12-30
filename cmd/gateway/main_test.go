package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	pb "tandem/gen"
	"tandem/internal/commitlog"
	"tandem/internal/model"
	"tandem/internal/rpc"
	"tandem/internal/sandbox"
	"tandem/internal/sequencer"
)

type localRunner struct{}

func (localRunner) Run(ctx context.Context, program, input string) (string, error) {
	return sandbox.Run(ctx, program, input)
}

func init() { sandbox.Warm() }

// startGateway runs a real gRPC sequencer and a gateway in front of it.
func startGateway(t *testing.T) (*httptest.Server, string) {
	ctx := context.Background()
	seq, err := sequencer.New(ctx, &commitlog.Memory{}, localRunner{})
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := rpc.Server("secret-token")
	pb.RegisterSequencerServer(server, seq)
	go server.Serve(lis)
	t.Cleanup(server.Stop)

	conn, err := rpc.Dial(lis.Addr().String(), "secret-token")
	if err != nil {
		t.Fatal(err)
	}
	g := &gateway{seq: pb.NewSequencerClient(conn), model: model.Fake{}, secret: []byte("k"), origins: []string{"http://ui.test"}}
	web := httptest.NewServer(g.handler())
	t.Cleanup(web.Close)
	return web, lis.Addr().String()
}

func dial(t *testing.T, ctx context.Context, url, origin string) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+"/ws",
		&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
}

// next reads messages until one of the wanted type arrives.
func next(t *testing.T, ctx context.Context, c *websocket.Conn, kind string) serverMsg {
	for {
		var m serverMsg
		if err := wsjson.Read(ctx, c, &m); err != nil {
			t.Fatal(err)
		}
		if m.Type == kind {
			return m
		}
		if m.Type == "error" {
			t.Fatalf("waiting for %s: %s", kind, m.Message)
		}
	}
}

func TestWebSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	web, seqAddr := startGateway(t)

	for _, origin := range []string{"http://evil.test", "", web.URL} {
		if _, res, err := dial(t, ctx, web.URL, origin); err == nil || res.StatusCode != http.StatusForbidden {
			t.Fatalf("origin %q was not refused: %v", origin, err)
		}
	}

	conn, res, err := dial(t, ctx, web.URL, "http://ui.test")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	if c := res.Cookies(); len(c) != 1 || !c[0].HttpOnly {
		t.Fatalf("session cookie: %v", c)
	}
	next(t, ctx, conn, "snapshot")
	edit := clientMsg{Type: "edit", TxID: "a1", RecordID: "p01", Field: "qty", Value: 99}
	if err := wsjson.Write(ctx, conn, edit); err != nil {
		t.Fatal(err)
	}
	// After the first snapshot, only what was committed is sent.
	var update struct {
		Entries []struct {
			Seq     string
			Changes []struct{ RecordId string }
		}
	}
	if err := json.Unmarshal(next(t, ctx, conn, "entries").Data, &update); err != nil || len(update.Entries) != 1 ||
		update.Entries[0].Seq != "2" || update.Entries[0].Changes[0].RecordId != "p01" {
		t.Fatalf("after edit: %+v %v", update, err)
	}

	// Without the token, as the runner would be, the sequencer refuses the call.
	conn2, err := rpc.Dial(seqAddr, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pb.NewSequencerClient(conn2).Edit(ctx, &pb.EditRequest{}); err == nil || !strings.Contains(err.Error(), "bad token") {
		t.Fatalf("unauthenticated call: %v", err)
	}
}

func TestAskApprove(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	web, _ := startGateway(t)
	ann, _, err := dial(t, ctx, web.URL, "http://ui.test")
	if err != nil {
		t.Fatal(err)
	}
	defer ann.CloseNow()
	eve, _, err := dial(t, ctx, web.URL, "http://ui.test")
	if err != nil {
		t.Fatal(err)
	}
	defer eve.CloseNow()

	proposal := func(kind string) clientMsg {
		var p struct{ Id, ProgramHash, DiffHash string }
		if err := json.Unmarshal(next(t, ctx, ann, kind).Data, &p); err != nil {
			t.Fatal(err)
		}
		return clientMsg{Type: "approve", ProposalID: p.Id, ProgramHash: p.ProgramHash, DiffHash: p.DiffHash}
	}
	write := func(c *websocket.Conn, m clientMsg) {
		if err := wsjson.Write(ctx, c, m); err != nil {
			t.Fatal(err)
		}
	}
	write(ann, clientMsg{Type: "ask", Request: "fill in total"})
	approve := proposal("proposal")

	// Another browser cannot use Ann's approval, whatever it sends.
	write(eve, approve)
	for {
		var m serverMsg
		if err := wsjson.Read(ctx, eve, &m); err != nil {
			t.Fatal(err)
		}
		if m.Type == "error" && m.Message == "not your approval" {
			break
		}
	}

	write(eve, clientMsg{Type: "edit", TxID: "e1", RecordID: "p02", Field: "qty", Value: 1000})
	for { // wait until the edit is in
		var u struct{ Entries []struct{ Seq string } }
		if json.Unmarshal(next(t, ctx, ann, "entries").Data, &u); len(u.Entries) > 0 && u.Entries[0].Seq == "2" {
			break
		}
	}
	write(ann, approve)
	write(ann, proposal("moved"))
	next(t, ctx, ann, "committed")
}
