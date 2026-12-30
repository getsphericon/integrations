package executor

import (
	"context"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor/internal/manifest"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/warehouse"
)

var checkConnection = operation[integrations.ConnectionChecker, *v1.CheckConnectionRequest, *v1.CheckConnectionResponse]{
	name: "CheckConnection",
	timeoutOf: func(req *v1.CheckConnectionRequest) time.Duration {
		if req.GetWarehouseFeed() != "" {
			return integrations.FeedCheckTimeout
		}
		return integrations.ConnectionCheckTimeout
	},
	of:     func(p integrations.Provider) integrations.ConnectionChecker { return p.Connection },
	method: integrations.ConnectionChecker.CheckConnection, rpc: v1.ExecutorV6ServiceClient.CheckConnection,
	// An adapter with any other account may offer the check too.
	declared: func(m *v1.ProviderManifest) bool {
		return manifest.UsesDataSourceAccount(m) || m.GetAdAudiences() != nil || m.GetAdSpend() != nil ||
			manifest.HasCapability(m, v1.Capability_CAPABILITY_TELEGRAM_BOT, v1.Capability_CAPABILITY_WAREHOUSE_FEED)
	},
	unsaid: true,
	refuse: withIssue(func(issue *v1.Issue) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}
	}),
	check: invalidUnless(func(req *v1.CheckConnectionRequest) bool {
		return (req.GetOauth() == nil || len(req.GetCredentials()) == 0) &&
			(req.GetWarehouseFeed() == "" || warehouse.ValidName(req.GetWarehouseFeed()))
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
