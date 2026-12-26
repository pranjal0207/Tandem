// The sequencer service: the only writer of the commit log.
package main

import (
	"cmp"
	"context"
	"log"
	"net"
	"os"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "tandem/gen"
	"tandem/internal/commitlog"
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
	seq, err := sequencer.New(ctx, store, remoteRunner{pb.NewRunnerClient(conn)})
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

type remoteRunner struct{ client pb.RunnerClient }

func (r remoteRunner) Run(ctx context.Context, program, input string) (string, error) {
	res, err := r.client.Run(ctx, &pb.RunRequest{Program: program, Input: input})
	if err != nil {
		return "", status.Error(codes.Unavailable, "sandbox unavailable")
	}
	if res.ErrorCode != "" {
		return "", status.Errorf(codes.FailedPrecondition, "the program failed: %s", res.ErrorCode)
	}
	return res.Output, nil
}
