// The runner service: executes untrusted programs. It holds no credentials and
// is deployed with no network egress.
package main

import (
	"cmp"
	"log"
	"net"
	"os"

	"google.golang.org/grpc"

	pb "tandem/gen"
	"tandem/internal/remote"
	"tandem/internal/sandbox"
)

func main() {
	lis, err := net.Listen("tcp", cmp.Or(os.Getenv("TANDEM_LISTEN"), "127.0.0.1:9002"))
	if err != nil {
		log.Fatal(err)
	}
	sandbox.Warm()
	server := grpc.NewServer()
	pb.RegisterRunnerServer(server, remote.NewServer(4))
	log.Printf("runner on %s", lis.Addr())
	log.Fatal(server.Serve(lis))
}
