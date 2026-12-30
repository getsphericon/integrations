package integrations

import (
	"context"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// ConnectionChecker inspects the account without sending messages or changing
// external state. A check for a Warehouse feed may make a table of its own and drops it again.
type ConnectionChecker interface {
	CheckConnection(context.Context, *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error)
}

const (
	connectionCheckTimeout = 5 * time.Second
	// A check for a Warehouse feed does what a feed does. Some databases run each step as a job of a second or more.
	feedCheckTimeout = 25 * time.Second
)

var checkConnection = operation[ConnectionChecker, *v1.CheckConnectionRequest, *v1.CheckConnectionResponse]{
	name: "CheckConnection", timeout: connectionCheckTimeout,
	longer: func(req *v1.CheckConnectionRequest) time.Duration {
		if req.GetWarehouseFeed() == "" {
			return 0
		}
		return feedCheckTimeout
	},
	of:     func(p Provider) ConnectionChecker { return p.Connection },
	method: ConnectionChecker.CheckConnection, rpc: v1.ExecutorV6ServiceClient.CheckConnection,
	// An adapter with any other account may offer the check too.
	declared: func(manifest *v1.ProviderManifest) bool {
		return usesDataSourceAccount(manifest) || manifest.GetAdAudiences() != nil ||
			hasCapability(manifest, v1.Capability_CAPABILITY_TELEGRAM_BOT, v1.Capability_CAPABILITY_WAREHOUSE_FEED)
	},
	unsaid: true,
	refuse: withIssue(func(issue *v1.Issue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}
	}),
	check: invalidUnless(func(req *v1.CheckConnectionRequest) bool {
		return (req.GetOauth() == nil || len(req.GetCredentials()) == 0) &&
			(req.GetWarehouseFeed() == "" || warehouseFeedName.MatchString(req.GetWarehouseFeed()))
	}),
}

func (r *Registry) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	return checkConnection.run(ctx, r, req)
}

func (r *remote) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	return checkConnection.call(ctx, r, req)
}

func (s *server) CheckConnection(ctx context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	return checkConnection.serve(ctx, s.executor, req)
}
