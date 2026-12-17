package shopify

import (
	"bytes"
	"context"
	"encoding/json"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

type shopCredentials interface {
	GetAccount() string
	GetAccessToken() string
}

func graphql[T any](ctx context.Context, a *Adapter, req shopCredentials, query string, variables map[string]any) (T, v1.CheckIssue, error) {
	var body struct {
		Data   T
		Errors []struct {
			Extensions struct{ Code string }
		}
	}
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return body.Data, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	issue, err := a.request(ctx, req.GetAccount(), graphqlPath, "application/json", req.GetAccessToken(), bytes.NewReader(payload), &body)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return body.Data, issue, err
	}
	for _, failure := range body.Errors {
		if failure.Extensions.Code == "ACCESS_DENIED" {
			return body.Data, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
		}
	}
	if len(body.Errors) != 0 {
		return body.Data, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
	}
	return body.Data, issue, nil
}
