// Package integrationstest serves a Registry over an in-memory gRPC
// connection, so a provider's tests run the same calls embedded and remote.
//
// Its providers are types with a Provider method, which puts the type itself in the fields. A type that
// embeds one of them inherits that method, and with it the embedded methods in the fields: to change an
// operation or the manifest, give the outer type a Provider method of its own that replaces the field.
package integrationstest

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

// Remote returns an Executor that reaches registry through a gRPC server
// stopped when the test ends. The connection asks gRPC to retry every operation, as
// a caller's may, so tests can prove that none is replayed.
func Remote(t testing.TB, registry *executor.Registry, options ...grpc.ServerOption) integrations.Executor {
	t.Helper()
	listener := bufconn.Listen(1 << 16)
	server := grpc.NewServer(options...)
	executor.RegisterServer(server, registry)
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
		// Without an RPC, cleanup can stop the server before Serve starts.
		if err := <-serveErr; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Error(err)
		}
	})

	conn, err := grpc.NewClient("passthrough:///fixture",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(`{
			"methodConfig": [{
				"name": [{"service": "`+integrationv1.ExecutorV6Service_ServiceDesc.ServiceName+`"}],
				"retryPolicy": {
					"MaxAttempts": 3,
					"InitialBackoff": "0.001s",
					"MaxBackoff": "0.001s",
					"BackoffMultiplier": 1,
					"RetryableStatusCodes": ["UNAVAILABLE"]
				}
			}]
		}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return executor.NewRemote(conn)
}
