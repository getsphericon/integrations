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
	client integrationv1.ExecutorV5ServiceClient
}

// NewRemote wraps an existing gRPC connection. Configure transport security and
// authentication on that connection.
func NewRemote(conn grpc.ClientConnInterface) Executor {
	return &remote{client: integrationv1.NewExecutorV5ServiceClient(conn)}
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

func (r *remote) SendSMS(ctx context.Context, req *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if refusal := refuseInvalidSMSUTF8(req); refusal != nil {
		return refusal, nil
	}
	if req == nil {
		req = &integrationv1.SendSMSRequest{}
	}
	// Commit the RPC when the request is sent so a configured gRPC retry
	// policy cannot replay it after the remote executor may have run it.
	response, err := r.client.SendSMS(ctx, req, grpc.MaxRetryRPCBufferSize(0))
	if err != nil {
		return nil, safeRPCError(err)
	}
	return response, nil
}

func safeRPCError(err error) error {
	switch status.Code(err) {
	case codes.DeadlineExceeded:
		return context.DeadlineExceeded
	case codes.Canceled:
		return context.Canceled
	default:
		return status.Error(status.Code(err), "executor RPC failed")
	}
}

type server struct {
	integrationv1.UnimplementedExecutorV5ServiceServer
	executor Executor
}

// RegisterServer attaches the reusable executor service to a gRPC server.
// Configure transport security and authentication on that server.
func RegisterServer(registrar grpc.ServiceRegistrar, executor Executor) {
	integrationv1.RegisterExecutorV5ServiceServer(registrar, &server{executor: executor})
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

func (s *server) SendSMS(ctx context.Context, req *integrationv1.SendSMSRequest) (*integrationv1.SendSMSResponse, error) {
	response, err := s.executor.SendSMS(ctx, req)
	if err != nil {
		return nil, serverError(err)
	}
	return response, nil
}

func serverError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, context.Canceled.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	}
	return status.Error(codes.Internal, errExecutorOperation.Error())
}
