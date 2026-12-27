package shopify

import (
	"context"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type shopCredentials interface {
	GetAccount() string
	GetAccessToken() string
}

func graphql[T any](ctx context.Context, a *Adapter, req shopCredentials, query string, variables map[string]any) (T, *v1.Issue, error) {
	var body struct{ Data T }
	request := a.service.Request(ctx).SetBody(map[string]any{"query": query, "variables": variables})
	_, issue, err := a.call(request, req.GetAccount(), graphqlPath, req.GetAccessToken(), &body)
	return body.Data, issue, err
}
