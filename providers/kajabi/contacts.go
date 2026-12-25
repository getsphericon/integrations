package kajabi

import (
	"context"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
)

const contactsPageSize = 100

type contact struct {
	Name       string
	Email      string
	Phone      string `json:"phone_number"`
	Subscribed bool
}

// ReadImportPage reads one page of the site's contacts in the order they were created, so that a new
// one moves nobody between pages. The checkpoint is the number of the next page. Kajabi lists no
// changes of a period, so every read is of all contacts.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	window := req.GetWindow()
	if req.GetStreamId() != contactsStream || window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
	}
	number := 1
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 {
		var err error
		if number, err = strconv.Atoi(string(checkpoint)); err != nil || number <= 1 {
			return nil, errResponse
		}
	}
	token, issue, err := a.authorize(ctx, req.GetCredentials())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	site := req.GetAccountId()
	if issue, err := a.bound(ctx, token, site); err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	query := pageQuery(number, contactsPageSize)
	query.Set("filter[site_id]", site)
	query.Set("sort", "created_at")
	var page listing
	_, issue, err = a.read(ctx, token, "/v1/contacts", query, &page)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	out := &v1.ReadImportPageResponse{Complete: page.Links.Next == "" || len(page.Data) == 0}
	if !out.Complete {
		out.Checkpoint = []byte(strconv.Itoa(number + 1))
	}
	for _, row := range page.Data {
		var person contact
		if !recordID.MatchString(row.ID) || row.attributes(&person) != nil {
			return nil, errResponse
		}
		if other := row.related("site"); other != "" && other != site {
			continue
		}
		phone := phonenumber.Pick(person.Phone)
		if person.Email == "" && phone == "" {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
				ExternalId: row.ID, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
			}}})
			continue
		}
		first, last, _ := strings.Cut(strings.TrimSpace(person.Name), " ")
		customer := &v1.Customer{ExternalId: row.ID, Email: person.Email, Phone: phone, FirstName: first, LastName: strings.TrimSpace(last)}
		// false is said of one who never answered as of one who left, so it says nothing.
		if person.Subscribed && person.Email != "" {
			customer.EmailSubscription = &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}})
	}
	return out, nil
}
