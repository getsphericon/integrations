package integrations

import (
	"context"
	"iter"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// AdAudienceExecutor keeps audiences of an advertising platform in step with lists of the caller.
type AdAudienceExecutor interface {
	// ReplaceAdAudience makes the audience hold members and nobody else. An adapter reads members to the
	// end before it changes anything at the platform, and returns the error they yield.
	ReplaceAdAudience(ctx context.Context, target *v1.AdAudienceTarget, members AdAudienceList) (*v1.ReplaceAdAudienceResponse, error)
	ReadAdAudience(context.Context, *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error)
	DeleteAdAudience(context.Context, *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error)
}

// AdAudienceList yields the people of an audience once. An error ends it and leaves the list incomplete.
type AdAudienceList = iter.Seq2[*v1.AdAudienceMember, error]

// AdSpendReader reads what an ad account spent by campaign and day. It keeps no state: the same days read again give
// the present figures.
type AdSpendReader interface {
	ReadAdSpend(context.Context, *v1.ReadAdSpendRequest) (*v1.ReadAdSpendResponse, error)
}
