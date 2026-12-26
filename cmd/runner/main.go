// The runner service: executes untrusted programs. It holds no credentials and
// is deployed with no network egress.
package main

import (
	"cmp"
	"context"
	"log"
	"net"
	"os"

	"google.golang.org/grpc"

	pb "tandem/gen"
	"tandem/internal/sandbox"
)

type runner struct {
	pb.UnimplementedRunnerServer
	slots chan struct{} // bounds how much sandbox memory is in use at once
}

func (r *runner) Run(ctx context.Context, req *pb.RunRequest) (*pb.RunResponse, error) {
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	output, err := sandbox.Run(ctx, req.Program, req.Input)
	if err != nil {
		return &pb.RunResponse{ErrorCode: err.Error()}, nil // sandbox errors are fixed codes
	}
	return &pb.RunResponse{Output: output}, nil
}

func main() {
	lis, err := net.Listen("tcp", cmp.Or(os.Getenv("TANDEM_LISTEN"), "127.0.0.1:9002"))
	if err != nil {
		log.Fatal(err)
	}
	sandbox.Warm()
	server := grpc.NewServer()
	pb.RegisterRunnerServer(server, &runner{slots: make(chan struct{}, 4)})
	log.Printf("runner on %s", lis.Addr())
	log.Fatal(server.Serve(lis))
}
