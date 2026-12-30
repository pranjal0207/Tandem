// The gateway service: serves the UI and speaks WebSocket to browsers and gRPC
// to the sequencer.
package main

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	pb "tandem/gen"
	"tandem/internal/model"
	"tandem/internal/rpc"
	"tandem/internal/workspace"
)

type gateway struct {
	seq     pb.SequencerClient
	model   model.Writer
	secret  []byte
	origins []string
	webDir  string
}

// clientMsg is everything a browser may send. The user is never among it.
type clientMsg struct {
	Type     string `json:"type"` // edit | ask | approve
	TxID     string `json:"txId"`
	RecordID string `json:"recordId"`
	Field    string `json:"field"`
	Value    any    `json:"value"`

	Request     string `json:"request"`
	ProposalID  string `json:"proposalId"`
	ProgramHash string `json:"programHash"`
	DiffHash    string `json:"diffHash"`
}

type serverMsg struct {
	Type    string          `json:"type"` // hello | snapshot | entries | proposal | moved | committed | error
	User    string          `json:"user,omitempty"`
	Model   string          `json:"model,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Message string          `json:"message,omitempty"`
}

func (g *gateway) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws", g.serveWS)
	mux.Handle("GET /", http.FileServer(http.Dir(g.webDir)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'") // no clickjacked approvals
		mux.ServeHTTP(w, r)
	})
}

func (g *gateway) sign(id string) string {
	mac := hmac.New(sha256.New, g.secret)
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil))
}

// session returns the caller's ID from the signed cookie, issuing one if needed.
// This is development auth: it tells browsers apart, it does not prove who someone is.
func (g *gateway) session(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie("tandem_session"); err == nil {
		id, mac, _ := strings.Cut(c.Value, ".")
		if hmac.Equal([]byte(mac), []byte(g.sign(id))) {
			return id
		}
	}
	b := make([]byte, 8)
	rand.Read(b)
	id := "user-" + hex.EncodeToString(b)
	http.SetCookie(w, &http.Cookie{Name: "tandem_session", Value: id + "." + g.sign(id),
		Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
	return id
}

func (g *gateway) serveWS(w http.ResponseWriter, r *http.Request) {
	// An explicit list, not "Origin matches Host", which DNS rebinding satisfies.
	if !slices.Contains(g.origins, r.Header.Get("Origin")) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	user := g.session(w, r)
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // checked above
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	send := func(m serverMsg) {
		wctx, done := context.WithTimeout(ctx, 10*time.Second)
		defer done()
		if wsjson.Write(wctx, conn, m) != nil {
			cancel()
		}
	}
	fail := func(err error) { send(serverMsg{Type: "error", Message: status.Convert(err).Message()}) }

	stream, err := g.seq.Watch(ctx, &pb.WatchRequest{})
	if err != nil {
		conn.Close(websocket.StatusTryAgainLater, "sequencer unavailable")
		return
	}
	send(serverMsg{Type: "hello", User: user, Model: g.model.Name()})
	go func() {
		defer cancel()
		for {
			update, err := stream.Recv()
			if err != nil {
				return
			}
			if update.Snapshot != nil {
				send(serverMsg{Type: "snapshot", Data: toJSON(update.Snapshot)})
			} else {
				send(serverMsg{Type: "entries", Data: toJSON(update)})
			}
		}
	}()

	var asking atomic.Bool
	for {
		var m clientMsg
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			return
		}
		switch m.Type {
		case "edit":
			value, err := structpb.NewValue(m.Value)
			if err != nil {
				fail(err)
				continue
			}
			if _, err := g.seq.Edit(ctx, &pb.EditRequest{User: user, TxId: m.TxID,
				RecordId: m.RecordID, Field: m.Field, Value: value}); err != nil {
				fail(err)
			}
		case "ask":
			// In the background, so edits keep flowing while the model writes.
			if !asking.CompareAndSwap(false, true) {
				send(serverMsg{Type: "error", Message: "still working on your last request"})
				continue
			}
			go func(request string) {
				defer asking.Store(false)
				p, err := g.ask(ctx, user, request)
				if err != nil {
					fail(err)
					return
				}
				send(serverMsg{Type: "proposal", Data: toJSON(p)})
			}(m.Request)
		case "approve":
			res, err := g.seq.Approve(ctx, &pb.ApproveRequest{User: user, ProposalId: m.ProposalID,
				ProgramHash: m.ProgramHash, DiffHash: m.DiffHash})
			switch {
			case err != nil:
				fail(err)
			case res.GetChanged() != nil:
				send(serverMsg{Type: "moved", Data: toJSON(res.GetChanged())})
			default:
				send(serverMsg{Type: "committed"})
			}
		default:
			send(serverMsg{Type: "error", Message: "unknown message type"})
		}
	}
}

// ask has the model write a program and previews it.
func (g *gateway) ask(ctx context.Context, user, request string) (*pb.Proposal, error) {
	if len(request) > 20_000 {
		return nil, errors.New("that request is too long")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	program, usage, err := g.model.Program(ctx, workspace.Fields, request)
	if err != nil {
		return nil, err
	}
	log.Printf("program written: %d input and %d output tokens", usage.Input, usage.Output)
	return g.seq.Propose(ctx, &pb.ProposeRequest{User: user, Program: program})
}

func toJSON(m proto.Message) json.RawMessage {
	b, err := protojson.MarshalOptions{EmitUnpopulated: true}.Marshal(m)
	if err != nil {
		log.Printf("marshal: %v", err)
		return []byte("null")
	}
	return b
}

func main() {
	token := os.Getenv("TANDEM_INTERNAL_TOKEN")
	if token == "" {
		log.Fatal("TANDEM_INTERNAL_TOKEN is required")
	}
	conn, err := rpc.Dial(cmp.Or(os.Getenv("TANDEM_SEQUENCER"), "127.0.0.1:9001"), token)
	if err != nil {
		log.Fatal(err)
	}
	// A new secret per start only signs everyone out, which costs nothing here.
	secret := make([]byte, 32)
	rand.Read(secret)
	listen := cmp.Or(os.Getenv("TANDEM_LISTEN"), "127.0.0.1:8080")
	g := &gateway{
		seq:    pb.NewSequencerClient(conn),
		model:  model.New(),
		secret: secret,
		origins: strings.Split(cmp.Or(os.Getenv("TANDEM_ORIGINS"),
			"http://localhost:8080,http://127.0.0.1:8080,http://localhost:3000"), ","),
		webDir: cmp.Or(os.Getenv("TANDEM_WEB"), "web/out"),
	}
	log.Printf("gateway on http://%s, programs by %s", listen, g.model.Name())
	log.Fatal((&http.Server{Addr: listen, Handler: g.handler(), ReadHeaderTimeout: 5 * time.Second}).ListenAndServe())
}
