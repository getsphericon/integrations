package executor_test

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// otherContracts are the names of the service in v0.1.0, in v0.3.0 and under a contract of another digest.
var otherContracts = []string{
	"integration.v1.ExecutorService", "integration.v1.ExecutorV4Service", "integration.v1.ExecutorService.0123456789abcdef",
}

// executorOf serves every operation under the name of a contract and counts the calls that arrive.
func executorOf(contract string, arrived *atomic.Int32) *grpc.Server {
	service := grpc.ServiceDesc{ServiceName: contract}
	for _, method := range v1.ExecutorService_ServiceDesc.Methods {
		service.Methods = append(service.Methods, grpc.MethodDesc{
			MethodName: method.MethodName,
			Handler: func(any, context.Context, func(any) error, grpc.UnaryServerInterceptor) (any, error) {
				arrived.Add(1)
				return &v1.ListProvidersResponse{}, nil
			},
		})
	}
	for _, stream := range v1.ExecutorService_ServiceDesc.Streams {
		stream.Handler = func(any, grpc.ServerStream) error {
			arrived.Add(1)
			return nil
		}
		service.Streams = append(service.Streams, stream)
	}
	server := grpc.NewServer()
	server.RegisterService(&service, nil)
	return server
}

// serveAt serves until the test ends or the server is stopped.
func serveAt(t *testing.T, server *grpc.Server) *bufconn.Listener {
	t.Helper()
	listener := bufconn.Listen(1 << 16)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener
}

// dialCurrent connects to the listener that current holds at the time.
func dialCurrent(t *testing.T, current *atomic.Pointer[bufconn.Listener]) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///current", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return current.Load().DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestACallerRefusesAnExecutorOfAnotherContract(t *testing.T) {
	for _, contract := range otherContracts {
		t.Run(contract, func(t *testing.T) {
			var arrived atomic.Int32
			var current atomic.Pointer[bufconn.Listener]
			same := grpc.NewServer()
			executor.RegisterServer(same, executor.NewRegistry())
			current.Store(serveAt(t, same))
			conn := dialCurrent(t, &current)
			remote := executor.NewRemote(conn)
			if _, err := remote.ListProviders(t.Context()); err != nil {
				t.Fatal(err)
			}

			// The connection is lost, and the next one leads to a copy of another contract.
			current.Store(serveAt(t, executorOf(contract, &arrived)))
			same.Stop()
			if !conn.WaitForStateChange(t.Context(), connectivity.Ready) {
				t.Fatal("the connection to the stopped copy stays")
			}
			for operation, call := range operationCalls {
				if response, err := call(t.Context(), remote, leastAccount(operation, 2)); !errors.Is(err, executor.ErrIncompatibleProtocol) {
					t.Errorf("%s answered %v, %v", operation, response, err)
				}
			}
			if manifests, err := remote.ListProviders(t.Context()); !errors.Is(err, executor.ErrIncompatibleProtocol) || len(manifests) != 0 {
				t.Errorf("ListProviders answered %v, %v", manifests, err)
			}
			if got := arrived.Load(); got != 0 {
				t.Errorf("%d calls arrived", got)
			}
		})
	}
}

func TestAnExecutorRefusesACallerOfAnotherContract(t *testing.T) {
	adapter := everyOperation{calls: &calls{}}
	registry := executor.NewRegistry()
	if err := registry.Register(adapter.direct()); err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	executor.RegisterServer(server, registry)
	if name := "integration.v1.ExecutorService." + proto.Digest(); len(server.GetServiceInfo()[name].Methods) == 0 {
		t.Errorf("%s is not among the services %v", name, server.GetServiceInfo())
	}
	var current atomic.Pointer[bufconn.Listener]
	current.Store(serveAt(t, server))
	conn := dialCurrent(t, &current)
	for _, contract := range otherContracts {
		request := &v1.SendSMSRequest{Account: leastAccount("SendSMS", 2)}
		err := conn.Invoke(t.Context(), "/"+contract+"/SendSMS", request, &v1.SendSMSResponse{})
		if got := adapter.calls.take(); status.Code(err) != codes.Unimplemented || len(got) != 0 {
			t.Errorf("a caller of %s reached %v and was answered %v", contract, got, err)
		}
	}
}
