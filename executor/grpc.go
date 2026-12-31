package executor

import (
	"context"
	"errors"
	"path"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor/internal/manifest"
	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// serviceName is the name the service has on the wire. The digest in it makes gRPC refuse every call between two
// sides of different contracts, also one on a connection that was made again to another copy of the executor.
var serviceName = integrationv1.ExecutorService_ServiceDesc.ServiceName + "." + proto.Digest()

// ErrIncompatibleProtocol means the remote executor and caller use different RPC contracts. Every operation returns
// it, and nothing of the call was carried out: a send that ends in it was certainly not made.
var ErrIncompatibleProtocol = errors.New("incompatible executor RPC protocol")

type remote struct {
	client integrationv1.ExecutorServiceClient
}

// NewRemote wraps an existing gRPC connection. Configure transport security and
// authentication on that connection.
func NewRemote(conn grpc.ClientConnInterface) integrations.Executor {
	return &remote{client: integrationv1.NewExecutorServiceClient(contractConn{conn})}
}

// contractConn calls the methods of the generated client under serviceName.
type contractConn struct{ grpc.ClientConnInterface }

func (c contractConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	return c.ClientConnInterface.Invoke(ctx, contractMethod(method), args, reply, opts...)
}

func (c contractConn) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	return c.ClientConnInterface.NewStream(ctx, desc, contractMethod(method), opts...)
}

func contractMethod(generated string) string {
	return "/" + serviceName + "/" + path.Base(generated)
}

func (r *remote) ListProviders(ctx context.Context) ([]*integrationv1.ProviderManifest, error) {
	response, err := r.client.ListProviders(ctx, &integrationv1.ListProvidersRequest{})
	if err != nil {
		return nil, safeRPCError(err)
	}
	for _, declared := range response.GetProviders() {
		if err := manifest.Check(declared); err != nil {
			return nil, err
		}
	}
	return response.GetProviders(), nil
}

func safeRPCError(err error) error {
	switch status.Code(err) {
	case codes.Unimplemented:
		// gRPC answers so for a service that the server does not have, before any handler runs. serverError makes no
		// error of an operation into it.
		return ErrIncompatibleProtocol
	case codes.InvalidArgument:
		return integrations.ErrInvalidRequest
	case codes.DeadlineExceeded:
		return context.DeadlineExceeded
	case codes.Canceled:
		return context.Canceled
	default:
		return status.Error(status.Code(err), "executor RPC failed")
	}
}

// server embeds Unsafe rather than Unimplemented, so that an operation of the contract it does not serve is
// an error of the compiler. The contract and the server are released together.
type server struct {
	integrationv1.UnsafeExecutorServiceServer
	executor integrations.Executor
}

// RegisterServer attaches the reusable executor service to a gRPC server.
// Configure transport security and authentication on that server. An executor other than a
// Registry or a remote one checks each request itself.
func RegisterServer(registrar grpc.ServiceRegistrar, executor integrations.Executor) {
	service := integrationv1.ExecutorService_ServiceDesc
	service.ServiceName = serviceName
	registrar.RegisterService(&service, &server{executor: executor})
}

func (s *server) ListProviders(ctx context.Context, _ *integrationv1.ListProvidersRequest) (*integrationv1.ListProvidersResponse, error) {
	providers, err := s.executor.ListProviders(ctx)
	if err != nil {
		return nil, serverError(err)
	}
	return &integrationv1.ListProvidersResponse{Providers: providers}, nil
}

func serverError(err error) error {
	switch {
	case errors.Is(err, integrations.ErrInvalidRequest):
		return status.Error(codes.InvalidArgument, integrations.ErrInvalidRequest.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, context.Canceled.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	}
	return status.Error(codes.Internal, errExecutorOperation.Error())
}
