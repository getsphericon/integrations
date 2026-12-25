package recurly

import (
	"context"
	"net/http"
	"net/url"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/structpb"
)

const accountsPath = "/accounts"

type person struct {
	ID        string
	Email     string
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Company   string
	Locale    string `json:"preferred_locale"`
	Address   *struct{ Phone string }
}

type accountPage struct {
	Data    []person
	HasMore bool `json:"has_more"`
	Next    string
}

// firstPage is the address of the list: every account in the order of creation, or those changed in a
// period in the order of the change, ascending so that a changed one moves ahead and not behind.
// Recurly includes both ends of a period.
func firstPage(window *v1.ImportReadWindow) (string, bool) {
	query := url.Values{"limit": {"200"}, "order": {"asc"}, "sort": {"created_at"}}
	for name, value := range map[string]string{"begin_time": window.GetUpdatedFrom(), "end_time": window.GetUpdatedUntil()} {
		if value == "" {
			continue
		}
		if _, err := time.Parse(time.RFC3339, value); err != nil {
			return "", false
		}
		query.Set(name, value)
		query.Set("sort", "updated_at")
	}
	return accountsPath + "?" + query.Encode(), true
}

// nextPage takes Recurly's address of the next page only as a path of the list, so that the key goes
// nowhere else.
func nextPage(address, host string) (string, bool) {
	next, err := url.Parse(address)
	if err != nil || next.Path != accountsPath || (next.Host != "" && next.Host != host) {
		return "", false
	}
	return next.RequestURI(), true
}

// ReadImportPage lists the accounts, all of them or those changed in a period. Recurly records no
// marketing consent.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	s, ok := accountOf(req.GetCredentials())
	if !ok {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	first, ok := firstPage(req.GetWindow())
	if !ok {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	path, cursor := first, string(req.GetCheckpoint())
	if cursor != "" {
		if path, ok = nextPage(cursor, s.host); !ok {
			path = first
		}
	}
	var page accountPage
	status, err := a.get(ctx, s, path, &page)
	// Recurly does not say how long a cursor lasts. A refused one would be refused for ever, so the
	// listing starts over.
	if err == nil && path != first && (status == http.StatusBadRequest || status == http.StatusNotFound) {
		page = accountPage{}
		status, err = a.get(ctx, s, first, &page)
	}
	if err != nil {
		return nil, err
	}
	if issue := billing.StatusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	out := &v1.ReadImportPageResponse{Complete: !page.HasMore}
	for _, row := range page.Data {
		if row.ID == "" {
			return nil, errResponse
		}
		properties := map[string]*structpb.Value{}
		if row.Company != "" {
			properties["custom.company"] = structpb.NewStringValue(row.Company)
		}
		var phone string
		if row.Address != nil {
			phone = phonenumber.Pick(row.Address.Phone)
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: row.ID, Email: row.Email, Phone: phone, Locale: row.Locale,
			FirstName: row.FirstName, LastName: row.LastName, Properties: properties,
		}}})
	}
	if page.HasMore {
		next, ok := nextPage(page.Next, s.host)
		if !ok || next == cursor {
			return nil, errResponse
		}
		out.Checkpoint = []byte(next)
	}
	return out, nil
}
