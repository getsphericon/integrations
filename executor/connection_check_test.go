package executor_test

import (
	"context"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// deadlineChecker records how long the check it is asked for has.
type deadlineChecker struct{ left chan time.Duration }

func (c deadlineChecker) CheckConnection(ctx context.Context, _ *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	deadline, _ := ctx.Deadline()
	c.left <- time.Until(deadline)
	return &v1.CheckConnectionResponse{}, nil
}

func TestOnlyACheckOfAFeedHasTheLongerLimit(t *testing.T) {
	checker := deadlineChecker{left: make(chan time.Duration, 1)}
	executors := operationExecutors(t, integrations.Provider{
		Manifest: bareManifest("direct"), Connection: checker, Settings: everyOperation{calls: &calls{}},
	})
	// A deadline of the caller that is longer than the limit does not extend it.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for mode, executor := range executors {
		for feed, limit := range map[string]time.Duration{
			"":             integrations.ConnectionCheckTimeout,
			"example-feed": integrations.FeedCheckTimeout,
		} {
			if _, err := executor.CheckConnection(ctx, &v1.CheckConnectionRequest{
				Account: leastAccount("CheckConnection", 2), WarehouseFeed: feed,
			}); err != nil {
				t.Fatalf("%s, feed %q: %v", mode, feed, err)
			}
			// What passed on the way to the adapter is far under the slack.
			if left := <-checker.left; left > limit || left < limit-3*time.Second {
				t.Errorf("%s, feed %q: the adapter has %v, want %v", mode, feed, left, limit)
			}
		}
	}
}
