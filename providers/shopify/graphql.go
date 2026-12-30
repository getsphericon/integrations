package shopify

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func graphql[T any](ctx context.Context, a *Adapter, shop *v1.Account, query string, variables map[string]any) (T, *v1.Issue, error) {
	var body struct {
		Data *T `exchange:"required"`
	}
	request := a.service.Request(ctx).SetBody(map[string]any{"query": query, "variables": variables})
	_, issue, err := a.call(request, shop.GetId(), graphqlPath, shop.GetOauth().GetAccessToken(), &body)
	if body.Data == nil {
		body.Data = new(T)
	}
	return *body.Data, issue, err
}
