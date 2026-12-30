package paddle

import (
	"context"
	"net/http"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"google.golang.org/protobuf/types/known/structpb"
)

type customer struct {
	ID      string
	Email   string
	Name    string
	Locale  string
	Consent bool `json:"marketing_consent"`
}

type pagination struct {
	HasMore bool `json:"has_more"`
}

type customerPage struct {
	Data []customer `exchange:"required"`
	Meta struct{ Pagination pagination }
}

// customers is the page after the customer cursor names, the first one without it, in the order of
// creation.
func (a *Adapter) customers(ctx context.Context, key, cursor string) (page customerPage, answer exchange.Answer, err error) {
	query := url.Values{"per_page": {"200"}, "order_by": {"id[ASC]"}}
	if cursor != "" {
		query.Set("after", cursor)
	}
	answer, err = a.get(ctx, key, "/customers?"+query.Encode(), &page)
	return page, answer, err
}

// ReadImportPage lists the active customers. Paddle does not filter them by their change, so the
// stream reads no changes.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	key := req.GetAccount().GetCredentials().GetValues()[keySetting]
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	cursor := string(req.GetCheckpoint())
	page, answer, err := a.customers(ctx, key, cursor)
	// A refused cursor would be refused for ever, so the listing starts over.
	if err == nil && cursor != "" && (answer.Status == http.StatusBadRequest || answer.Status == http.StatusNotFound) {
		page, answer, err = a.customers(ctx, key, "")
	}
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: answer.Issue}, nil
	}
	more := page.Meta.Pagination.HasMore
	out := &v1.ReadImportPageResponse{Complete: !more}
	for _, row := range page.Data {
		if row.ID == "" {
			return nil, errResponse
		}
		properties := map[string]*structpb.Value{}
		if row.Name != "" {
			properties["custom.name"] = structpb.NewStringValue(row.Name)
		}
		person := &v1.Customer{ExternalId: row.ID, Email: row.Email, Locale: row.Locale, Properties: properties}
		// False is what a customer who was never asked has too, so it is no answer.
		if row.Consent {
			person.EmailSubscription = &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: person}})
	}
	if more {
		if len(page.Data) == 0 || page.Data[len(page.Data)-1].ID == cursor {
			return nil, errResponse
		}
		out.Checkpoint = []byte(page.Data[len(page.Data)-1].ID)
	}
	return out, nil
}
