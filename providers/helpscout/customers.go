package helpscout

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
)

type entry struct {
	Value string
}

type customer struct {
	ID        int64
	FirstName string    `json:"firstName"`
	LastName  string    `json:"lastName"`
	UpdatedAt time.Time `json:"updatedAt"`
	Embedded  struct {
		Emails []entry
		Phones []entry
	} `json:"_embedded"`
}

// ReadImportPage reads one page of the customers. The checkpoint is the cursor of the next page. The
// list is ordered by creation, newest first, so a change during the read moves no one between pages.
// It takes no end of a period, so a customer changed at or after it is left for the next read.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	query := url.Values{}
	var until time.Time
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		end, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		if fromErr != nil || untilErr != nil || !from.Before(end) {
			return &v1.ReadImportPageResponse{Issue: v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED}, nil
		}
		until = end
		// modifiedSince takes whole seconds and returns what changed after it, and the start is inclusive.
		query.Set("modifiedSince", from.UTC().Truncate(time.Second).Add(-time.Second).Format(time.RFC3339))
	}
	cursor := string(req.GetCheckpoint())
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	token, issue, err := a.authorize(ctx, req.GetCredentials())
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	path := "/v3/customers"
	if len(query) != 0 {
		path += "?" + query.Encode()
	}
	var page struct {
		Embedded struct{ Customers []customer } `json:"_embedded"`
		Links    struct {
			Next struct{ Href string }
		} `json:"_links"`
	}
	status, err := a.send(ctx, token, http.MethodGet, path, nil, &page)
	if err != nil {
		return nil, err
	}
	if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	// Only the cursor is taken from the link, so the token goes to no address an answer names.
	var next string
	if href := page.Links.Next.Href; href != "" {
		link, err := url.Parse(href)
		if err != nil {
			return nil, errResponse
		}
		if next = link.Query().Get("cursor"); next == "" || next == cursor {
			return nil, errResponse
		}
	}
	out := &v1.ReadImportPageResponse{Checkpoint: []byte(next), Complete: next == ""}
	for _, row := range page.Embedded.Customers {
		if row.ID <= 0 {
			return nil, errResponse
		}
		if !until.IsZero() && !row.UpdatedAt.Before(until) {
			continue
		}
		id := strconv.FormatInt(row.ID, 10)
		var email string
		for _, address := range row.Embedded.Emails {
			if email = address.Value; email != "" {
				break
			}
		}
		numbers := make([]string, 0, len(row.Embedded.Phones))
		for _, phone := range row.Embedded.Phones {
			if phone.Value != "" {
				numbers = append(numbers, phone.Value)
			}
		}
		phone := phonenumber.Pick(numbers...)
		if email == "" && phone == "" {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
				ExternalId: id, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
			}}})
			continue
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: id, Email: email, Phone: phone, FirstName: row.FirstName, LastName: row.LastName,
		}}})
	}
	return out, nil
}
