package stripe

import (
	"cmp"
	"context"
	"net/http"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/structpb"
)

type customer struct {
	ID               string `exchange:"required"`
	Deleted          bool
	Email            string
	Name             string
	Phone            string
	PreferredLocales []string `json:"preferred_locales"`
}

type customerPage struct {
	Data    []customer `exchange:"required"`
	HasMore bool       `json:"has_more"`
}

// customers is the page of the list after the customer cursor names, the first one without it.
func (a *Adapter) customers(ctx context.Context, key, cursor string) (page customerPage, answer exchange.Answer, err error) {
	query := url.Values{"limit": {"100"}}
	if cursor != "" {
		query.Set("starting_after", cursor)
	}
	answer, err = a.get(ctx, key, "/v1/customers", query, &page)
	return page, answer, err
}

// ReadImportPage lists the customers, newest first. Stripe filters them by their creation and not by
// their change, so the stream reads no changes. It records no marketing consent.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	key := req.GetAccount().GetCredentials().GetValues()[keySetting]
	if !restricted(key) {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	cursor := string(req.GetCheckpoint())
	page, answer, err := a.customers(ctx, key, cursor)
	// Stripe does not say that a cursor outlives its customer. A refused one would be refused for
	// ever, so the listing starts over: the customers read again are the same ones by their ids.
	if err == nil && cursor != "" && (answer.Status == http.StatusBadRequest || answer.Status == http.StatusNotFound) {
		page, answer, err = a.customers(ctx, key, "")
	}
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: answer.Issue}, nil
	}
	out := &v1.ReadImportPageResponse{Complete: !page.HasMore}
	for _, row := range page.Data {
		if row.ID == "" {
			return nil, errResponse
		}
		properties := map[string]*structpb.Value{}
		if row.Name != "" {
			properties["custom.name"] = structpb.NewStringValue(row.Name)
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: row.ID, Email: row.Email, Phone: phonenumber.Pick(row.Phone), Locale: cmp.Or(row.PreferredLocales...), Properties: properties,
		}}})
	}
	if page.HasMore {
		if len(page.Data) == 0 || page.Data[len(page.Data)-1].ID == cursor {
			return nil, errResponse
		}
		out.Checkpoint = []byte(page.Data[len(page.Data)-1].ID)
	}
	return out, nil
}
