package shopify

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var customerID = regexp.MustCompile(`^gid://shopify/Customer/([0-9]+)$`)

const customerFields = `{
  id firstName lastName locale
  defaultEmailAddress { emailAddress marketingState marketingUpdatedAt marketingOptInLevel }
  defaultPhoneNumber { phoneNumber }
  metafields(first: 10, namespace: "custom") {
    nodes { namespace key type value }
    pageInfo { hasNextPage endCursor }
  }
}`

const customerQuery = `query Customers($after: String, $filter: String) {
  customers(first: 10, after: $after, sortKey: ID, query: $filter) {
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
	DefaultEmailAddress             struct {
		EmailAddress, MarketingState, MarketingOptInLevel string
		MarketingUpdatedAt                                time.Time
	}
	DefaultPhoneNumber struct{ PhoneNumber string }
	Metafields         metafields
}

type customerGraphQLData struct {
	Customers *struct {
		Nodes    []customer
		PageInfo pageInfo
	}
	Customer *struct {
		Metafields metafields
	}
}

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	switch req.GetStreamId() {
	case "customers":
		return a.readCustomerPage(ctx, req)
	case "orders":
		return a.readOrderPage(ctx, req)
	default:
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
}

func (a *Adapter) readCustomerPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	// A nil filter reads every customer.
	var filter any
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		updated, ok := updatedFilter(window)
		if !ok {
			return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
		}
		filter = updated
	}
	page, issue, err := graphql[customerGraphQLData](ctx, a, req.GetAccount(), customerQuery,
		map[string]any{"after": cursorValue(string(req.GetCheckpoint())), "filter": filter})
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if page.Customers == nil {
		return nil, errResponse
	}
	list := page.Customers
	out := &v1.ReadImportPageResponse{AccountKey: strings.TrimSuffix(req.GetAccount().GetId(), ".myshopify.com"), Complete: !list.PageInfo.HasNextPage}
	if list.PageInfo.HasNextPage {
		if list.PageInfo.EndCursor == "" || list.PageInfo.EndCursor == string(req.GetCheckpoint()) {
			return nil, errResponse
		}
		out.Checkpoint = []byte(list.PageInfo.EndCursor)
	}
	for _, row := range list.Nodes {
		match := customerID.FindStringSubmatch(row.ID)
		if match == nil {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: row.ID, Reason: invalid},
			}})
			continue
		}
		props, issue, err := a.customerProperties(ctx, req.GetAccount(), row)
		if err != nil || issue != nil {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: match[1], Email: row.DefaultEmailAddress.EmailAddress, Phone: row.DefaultPhoneNumber.PhoneNumber,
			FirstName: row.FirstName, LastName: row.LastName, Locale: row.Locale, Properties: props,
			EmailSubscription: row.emailSubscription(), EmailProven: row.emailProven(),
		}}})
	}
	return out, nil
}

func (row customer) emailSubscription() *v1.EmailSubscription {
	address := row.DefaultEmailAddress
	if address.EmailAddress == "" {
		return nil
	}
	subscription := &v1.EmailSubscription{}
	switch address.MarketingState {
	case "SUBSCRIBED":
		subscription.State = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED
	case "UNSUBSCRIBED":
		subscription.State = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED
	default:
		return nil // never asked, waiting for the confirmation, or an address Shopify calls invalid
	}
	if !address.MarketingUpdatedAt.IsZero() {
		subscription.RecordedAt = timestamppb.New(address.MarketingUpdatedAt)
	}
	return subscription
}

// emailProven says whether Shopify records a confirmed opt-in for the address. The README says what that is worth. The
// level is the one in force when the consent was given, so a PENDING customer has it before the click, and an
// UNSUBSCRIBED one may never have clicked.
func (row customer) emailProven() bool {
	address := row.DefaultEmailAddress
	return address.EmailAddress != "" && address.MarketingState == "SUBSCRIBED" && address.MarketingOptInLevel == "CONFIRMED_OPT_IN"
}

func (a *Adapter) customerProperties(ctx context.Context, shop *v1.Account, row customer) (map[string]*structpb.Value, *v1.Issue, error) {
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
			return values, nil, nil
		}
		cursor := fields.PageInfo.EndCursor
		if cursor == "" || cursor == previous {
			return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
		}
		page, issue, err := graphql[customerGraphQLData](ctx, a, shop, morePropertiesQuery, map[string]any{"id": row.ID, "after": cursor})
		if err != nil || issue != nil {
			return nil, issue, err
		}
		if page.Customer == nil {
			return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
		}
		fields, previous = page.Customer.Metafields, cursor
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

func cursorValue(cursor string) any {
	if cursor == "" {
		return nil
	}
	return cursor
}
