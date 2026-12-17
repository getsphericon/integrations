package shopify

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

const customerFields = `{
  id firstName lastName locale
  defaultEmailAddress { emailAddress }
  defaultPhoneNumber { phoneNumber }
  metafields(first: 10, namespace: "custom") {
    nodes { namespace key type value }
    pageInfo { hasNextPage endCursor }
  }
}`

const customerQuery = `query Customers($after: String) {
  customers(first: 10, after: $after, sortKey: ID) {
    nodes ` + customerFields + `
    pageInfo { hasNextPage endCursor }
  }
}`

const morePropertiesQuery = `query CustomerProperties($id: ID!, $after: String) {
  customer(id: $id) {
    metafields(first: 10, namespace: "custom", after: $after) {
      nodes { namespace key type value }
      pageInfo { hasNextPage endCursor }
    }
  }
}`

type pageInfo struct {
	HasNextPage bool
	EndCursor   string
}

type metafield struct {
	Namespace, Key, Type, Value string
}

type metafields struct {
	Nodes    []metafield
	PageInfo pageInfo
}

type customer struct {
	ID, FirstName, LastName, Locale string
	DefaultEmailAddress             struct{ EmailAddress string }
	DefaultPhoneNumber              struct{ PhoneNumber string }
	Metafields                      metafields
}

type customerGraphQLResponse struct {
	Data struct {
		Customers *struct {
			Nodes    []customer
			PageInfo pageInfo
		}
		Customer *struct {
			Metafields metafields
		}
	}
	Errors []struct {
		Extensions struct{ Code string }
	}
}

func (a *Adapter) ListCustomers(ctx context.Context, req *v1.ListCustomersRequest) (*v1.ListCustomersResponse, error) {
	page, issue, err := a.customerGraphQL(ctx, req, customerQuery, map[string]any{"after": cursorValue(req.GetPageToken())})
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ListCustomersResponse{Issue: issue}, err
	}
	if page.Data.Customers == nil {
		return nil, errResponse
	}
	list := page.Data.Customers
	out := &v1.ListCustomersResponse{}
	if list.PageInfo.HasNextPage {
		if list.PageInfo.EndCursor == "" || list.PageInfo.EndCursor == req.GetPageToken() {
			return nil, errResponse
		}
		out.NextPageToken = list.PageInfo.EndCursor
	}
	for _, row := range list.Nodes {
		if !strings.HasPrefix(row.ID, "gid://shopify/Customer/") {
			return nil, errResponse
		}
		props, issue, err := a.customerProperties(ctx, req, row)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return &v1.ListCustomersResponse{Issue: issue}, err
		}
		out.Customers = append(out.Customers, &v1.Customer{
			ExternalId: row.ID, Email: row.DefaultEmailAddress.EmailAddress, Phone: row.DefaultPhoneNumber.PhoneNumber,
			FirstName: row.FirstName, LastName: row.LastName, Locale: row.Locale, Properties: props,
		})
	}
	return out, nil
}

func (a *Adapter) customerProperties(ctx context.Context, req *v1.ListCustomersRequest, row customer) (map[string]*structpb.Value, v1.CheckIssue, error) {
	values := make(map[string]*structpb.Value)
	fields := row.Metafields
	var previous string
	for {
		for _, prop := range fields.Nodes {
			if value := prop.normalized(); value != nil {
				values[prop.Namespace+"."+prop.Key] = value
			}
		}
		if !fields.PageInfo.HasNextPage {
			return values, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
		cursor := fields.PageInfo.EndCursor
		if cursor == "" || cursor == previous {
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		page, issue, err := a.customerGraphQL(ctx, req, morePropertiesQuery, map[string]any{"id": row.ID, "after": cursor})
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		if page.Data.Customer == nil {
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		fields, previous = page.Data.Customer.Metafields, cursor
	}
}

func (f metafield) normalized() *structpb.Value {
	if f.Namespace != "custom" || len(f.Key) > 40 || len(f.Value) > 1024 {
		return nil
	}
	key := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(f.Key))
	for _, technical := range []string{"token", "secret", "password", "credential", "apikey", "privatekey", "authorization", "multipass"} {
		if strings.Contains(key, technical) {
			return nil
		}
	}
	switch f.Type {
	case "single_line_text_field", "date":
		return structpb.NewStringValue(f.Value)
	case "number_integer", "number_decimal":
		if n, err := strconv.ParseFloat(f.Value, 64); err == nil {
			return structpb.NewNumberValue(n)
		}
	case "boolean":
		if b, err := strconv.ParseBool(f.Value); err == nil {
			return structpb.NewBoolValue(b)
		}
	}
	return nil
}

func (a *Adapter) customerGraphQL(ctx context.Context, req *v1.ListCustomersRequest, query string, variables map[string]any) (customerGraphQLResponse, v1.CheckIssue, error) {
	var body customerGraphQLResponse
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return body, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
	}
	issue, err := a.request(ctx, req.GetAccount(), graphqlPath, "application/json", req.GetAccessToken(), bytes.NewReader(payload), &body)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return body, issue, err
	}
	for _, failure := range body.Errors {
		if failure.Extensions.Code == "ACCESS_DENIED" {
			return body, v1.CheckIssue_CHECK_ISSUE_PERMISSION_DENIED, nil
		}
	}
	if len(body.Errors) != 0 {
		return body, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, nil
	}
	return body, issue, nil
}

func cursorValue(cursor string) any {
	if cursor == "" {
		return nil
	}
	return cursor
}
