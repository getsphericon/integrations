package integrations

import (
	"context"
	"errors"

	integrationv1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const protocolVersion = 6

// ErrIncompatibleProtocol means the remote executor and caller use different RPC contracts.
var ErrIncompatibleProtocol = errors.New("incompatible executor RPC protocol")

type remote struct {
	client integrationv1.ExecutorV6ServiceClient
}

// NewRemote wraps an existing gRPC connection. Configure transport security and
// authentication on that connection.
func NewRemote(conn grpc.ClientConnInterface) Executor {
	return &remote{client: integrationv1.NewExecutorV6ServiceClient(conn)}
}

func (r *remote) ListProviders(ctx context.Context) ([]*integrationv1.ProviderManifest, error) {
	response, err := r.client.ListProviders(ctx, &integrationv1.ListProvidersRequest{ProtocolVersion: protocolVersion})
	switch status.Code(err) {
	case codes.Unimplemented, codes.FailedPrecondition:
		return nil, ErrIncompatibleProtocol
	case codes.OK:
		if response.GetProtocolVersion() != protocolVersion {
			return nil, ErrIncompatibleProtocol
		}
		for _, manifest := range response.GetProviders() {
			if err := validateManifest(manifest); err != nil {
				return nil, err
			}
		}
		return response.GetProviders(), nil
	default:
		return nil, safeRPCError(err)
	}
}

func safeRPCError(err error) error {
	switch status.Code(err) {
	case codes.InvalidArgument:
		return ErrInvalidRequest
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
	integrationv1.UnsafeExecutorV6ServiceServer
	executor Executor
}

// RegisterServer attaches the reusable executor service to a gRPC server.
// Configure transport security and authentication on that server. An executor other than a
// Registry or a remote one checks each request itself.
func RegisterServer(registrar grpc.ServiceRegistrar, executor Executor) {
	integrationv1.RegisterExecutorV6ServiceServer(registrar, &server{executor: executor})
}

func (s *server) ListProviders(ctx context.Context, req *integrationv1.ListProvidersRequest) (*integrationv1.ListProvidersResponse, error) {
	if req.GetProtocolVersion() != protocolVersion {
		return nil, status.Error(codes.FailedPrecondition, ErrIncompatibleProtocol.Error())
	}
	providers, err := s.executor.ListProviders(ctx)
	if err != nil {
		return nil, serverError(err)
	}
	return &integrationv1.ListProvidersResponse{Providers: providers, ProtocolVersion: protocolVersion}, nil
}

func serverError(err error) error {
	switch {
	case errors.Is(err, ErrInvalidRequest):
		return status.Error(codes.InvalidArgument, ErrInvalidRequest.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, context.Canceled.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	}
	return status.Error(codes.Internal, errExecutorOperation.Error())
}
