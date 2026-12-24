package stripe

import (
	"cmp"
	"context"
	"net/http"
	"net/url"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/structpb"
)

type customer struct {
	ID               string
	Deleted          bool
	Email            string
	Name             string
	Phone            string
	PreferredLocales []string `json:"preferred_locales"`
}

type customerPage struct {
	Data    []customer
	HasMore bool `json:"has_more"`
}

// customers is the page of the list after the customer cursor names, the first one without it.
func (a *Adapter) customers(ctx context.Context, key, cursor string) (page customerPage, status int, err error) {
	query := url.Values{"limit": {"100"}}
	if cursor != "" {
		query.Set("starting_after", cursor)
	}
	status, err = a.get(ctx, key, "/v1/customers?"+query.Encode(), &page)
	return page, status, err
}

// ReadImportPage lists the customers, newest first. Stripe filters them by their creation and not by
// their change, so the stream reads no changes. It records no marketing consent. A customer without
// an id is named as skipped.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	key := req.GetCredentials()[keySetting]
	if !restricted(key) {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	cursor := string(req.GetCheckpoint())
	page, status, err := a.customers(ctx, key, cursor)
	// Stripe does not say that a cursor outlives its customer. A refused one would be refused for
	// ever, so the listing starts over: the customers read again are the same ones by their ids.
	if err == nil && cursor != "" && (status == http.StatusBadRequest || status == http.StatusNotFound) {
		page, status, err = a.customers(ctx, key, "")
	}
	if err != nil {
		return nil, err
	}
	if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	out := &v1.ReadImportPageResponse{Complete: !page.HasMore}
	for _, row := range page.Data {
		if row.ID == "" {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID},
			}})
			continue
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
		if len(page.Data) == 0 || page.Data[len(page.Data)-1].ID == "" || page.Data[len(page.Data)-1].ID == cursor {
			return nil, errResponse
		}
		out.Checkpoint = []byte(page.Data[len(page.Data)-1].ID)
	}
	return out, nil
}
