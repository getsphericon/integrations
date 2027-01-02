package chargebee

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/structpb"
)

type customer struct {
	ID        string
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Email     string
	Phone     string
	Company   string
	Locale    string
}

type customerPage struct {
	List []struct {
		Customer customer
	} `exchange:"required"`
	NextOffset string `json:"next_offset"`
}

// customers is the page of the list the offset names, the first one without it. The list is in the
// order of creation, which no change moves.
func (a *Adapter) customers(ctx context.Context, s account, offset string, filter url.Values) (page customerPage, answer exchange.Answer, err error) {
	query := url.Values{"limit": {"100"}, "sort_by[asc]": {"created_at"}}
	maps.Copy(query, filter)
	if offset != "" {
		query.Set("offset", offset)
	}
	answer, err = a.get(ctx, s, "/customers?"+query.Encode(), &page)
	return page, answer, err
}

// updated is the filter of a period. Chargebee does not say whether its bounds are inclusive, so each
// is widened by what a second can hold: a record read twice is the same one by its id.
func updated(window *v1.ImportReadWindow) (url.Values, bool) {
	filter := url.Values{}
	if from := window.GetUpdatedFrom(); from != "" {
		at, err := time.Parse(time.RFC3339, from)
		if err != nil {
			return nil, false
		}
		filter.Set("updated_at[after]", strconv.FormatInt(at.Unix()-1, 10))
	}
	if until := window.GetUpdatedUntil(); until != "" {
		at, err := time.Parse(time.RFC3339, until)
		if err != nil {
			return nil, false
		}
		filter.Set("updated_at[before]", strconv.FormatInt(at.Unix()+1, 10))
	}
	return filter, true
}

// ReadImportPage lists the customers, all of them or those changed in a period. Chargebee records no
// marketing consent.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	s, ok := accountOf(req.GetAccount().GetCredentials().GetValues())
	// The credentials must be of the connected site.
	if !ok || s.site != req.GetAccount().GetId() {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	filter, ok := updated(req.GetWindow())
	if !ok {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
	}
	offset := string(req.GetCheckpoint())
	page, answer, err := a.customers(ctx, s, offset, filter)
	// Chargebee does not say how long an offset lasts. A refused one would be refused for ever, so the
	// listing starts over.
	if err == nil && offset != "" && answer.Status == http.StatusBadRequest {
		page, answer, err = a.customers(ctx, s, "", filter)
	}
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: answer.Issue}, nil
	}
	out := &v1.ReadImportPageResponse{Complete: page.NextOffset == ""}
	for _, row := range page.List {
		person := row.Customer
		if person.ID == "" {
			return nil, errResponse
		}
		properties := map[string]*structpb.Value{}
		if person.Company != "" {
			properties["custom.company"] = structpb.NewStringValue(person.Company)
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: person.ID, Email: person.Email, Phone: phonenumber.Pick(person.Phone), Locale: person.Locale,
			FirstName: person.FirstName, LastName: person.LastName, Properties: properties,
		}}})
	}
	if page.NextOffset != "" {
		if page.NextOffset == offset {
			return nil, errResponse
		}
		out.Checkpoint = []byte(page.NextOffset)
	}
	return out, nil
}
