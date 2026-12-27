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

func graphql[T any](ctx context.Context, a *Adapter, req shopCredentials, query string, variables map[string]any) (T, *v1.Issue, error) {
	var body struct {
		Data   T
		Errors []graphqlError
	}
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return body.Data, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
	}
	issue, err := a.request(ctx, req.GetAccount(), graphqlPath, "application/json", req.GetAccessToken(), bytes.NewReader(payload), &body)
	if err != nil || issue != nil {
		return body.Data, issue, err
	}
	return body.Data, errorsIssue(body.Errors), nil
}

type graphqlError struct {
	Extensions struct{ Code string }
}

// errorsIssue is what the errors of a GraphQL answer say, unspecified when it has none.
func errorsIssue(errors []graphqlError) *v1.Issue {
	var issue *v1.Issue
	for _, failure := range errors {
		switch failure.Extensions.Code {
		case "ACCESS_DENIED":
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
		case "THROTTLED":
			issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
		default:
			return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		}
	}
	return issue
}
