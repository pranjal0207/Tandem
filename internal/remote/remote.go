// Package remote is the gRPC hop between the sequencer and the sandbox runner.
package remote

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "tandem/gen"
	"tandem/internal/sandbox"
)

// Server runs programs in the sandbox.
type Server struct {
	pb.UnimplementedRunnerServer
	slots chan struct{} // bounds how much sandbox memory is in use at once
}

func NewServer(slots int) *Server { return &Server{slots: make(chan struct{}, slots)} }

func (s *Server) Run(ctx context.Context, req *pb.RunRequest) (*pb.RunResponse, error) {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	output, err := sandbox.Run(ctx, req.Program, req.Input)
	if err != nil {
		return &pb.RunResponse{ErrorCode: err.Error()}, nil // sandbox errors are fixed codes
	}
	return &pb.RunResponse{Output: output}, nil
}

// Runner is the sequencer's side of the hop.
type Runner struct{ Client pb.RunnerClient }

func (r Runner) Run(ctx context.Context, program, input string) (string, error) {
	res, err := r.Client.Run(ctx, &pb.RunRequest{Program: program, Input: input})
	if err != nil {
		return "", status.Error(codes.Unavailable, "sandbox unavailable")
	}
	if res.ErrorCode != "" {
		return "", status.Errorf(codes.FailedPrecondition, "the program failed: %s", res.ErrorCode)
	}
	return res.Output, nil
}
