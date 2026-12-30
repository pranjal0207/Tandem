// The sequencer service: the only writer of the commit log.
package main

import (
	"cmp"
	"context"
	"log"
	"net"
	"os"

	pb "tandem/gen"
	"tandem/internal/commitlog"
	"tandem/internal/remote"
	"tandem/internal/rpc"
	"tandem/internal/sequencer"
)

func main() {
	ctx := context.Background()
	token := os.Getenv("TANDEM_INTERNAL_TOKEN")
	if token == "" {
		log.Fatal("TANDEM_INTERNAL_TOKEN is required")
	}

	var store commitlog.Log = &commitlog.Memory{}
	if os.Getenv("TANDEM_LOG") != "memory" {
		dynamo, err := commitlog.NewDynamo(ctx, os.Getenv("DYNAMODB_ENDPOINT"),
			cmp.Or(os.Getenv("TANDEM_TABLE"), "tandem-log"), "default")
		if err != nil {
			log.Fatal(err)
		}
		store = dynamo
	}

	conn, err := rpc.Dial(cmp.Or(os.Getenv("TANDEM_RUNNER"), "127.0.0.1:9002"), "") // the runner gets no token
	if err != nil {
		log.Fatal(err)
	}
	seq, err := sequencer.New(ctx, store, remote.Runner{Client: pb.NewRunnerClient(conn)})
	if err != nil {
		log.Fatal(err)
	}
	lis, err := net.Listen("tcp", cmp.Or(os.Getenv("TANDEM_LISTEN"), "127.0.0.1:9001"))
	if err != nil {
		log.Fatal(err)
	}
	server := rpc.Server(token)
	pb.RegisterSequencerServer(server, seq)
	log.Printf("sequencer on %s", lis.Addr())
	log.Fatal(server.Serve(lis))
}
