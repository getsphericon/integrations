package intercom

import (
	"context"
	"net/http"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	pageSize = 150
	// indexLag is how long a change may take to show in a search, read again on top of the overlap of
	// the caller's windows.
	indexLag = 10 * time.Minute
	// dayMargin widens a search. Intercom documents its date filters both as exact and as cut to the
	// day of the workspace's timezone, where ">" starts at the next day and "<" ends before the day.
	dayMargin = 48 * time.Hour
)

type contact struct {
	ID           string `exchange:"required"`
	Role         string
	Email        string
	Phone        string
	Name         string
	Language     string `json:"language_override"`
	Unsubscribed bool   `json:"unsubscribed_from_emails"`
	Spam         bool   `json:"marked_email_as_spam"`
	UpdatedAt    int64  `json:"updated_at"`
}

// person says whether the contact is a user or a lead, the roles of a person Intercom knows.
func (c contact) person() bool { return c.Role == "user" || c.Role == "lead" }

// names splits the one name Intercom keeps at its first space.
func (c contact) names() (first, last string) {
	first, last, _ = strings.Cut(strings.TrimSpace(c.Name), " ")
	return first, strings.TrimSpace(last)
}

// subscription reports the person's refusal, without a time since Intercom records none. An unset flag
// is the default of every contact, so it is no consent.
func (c contact) subscription() *v1.EmailSubscription {
	if c.Email == "" || !c.Unsubscribed && !c.Spam {
		return nil
	}
	return &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
}

type filter struct {
	Field    string `json:"field,omitempty"`
	Operator string `json:"operator"`
	Value    any    `json:"value"`
}

type search struct {
	Query      filter            `json:"query"`
	Sort       map[string]string `json:"sort"`
	Pagination map[string]any    `json:"pagination"`
}

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	query := filter{Field: "updated_at", Operator: ">", Value: 0}
	var from, until time.Time
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		var fromErr, untilErr error
		from, fromErr = time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		until, untilErr = time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		if fromErr != nil || untilErr != nil || !from.Before(until) {
			return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
		}
		from = from.Add(-indexLag).Truncate(time.Second)
		query = filter{Operator: "AND", Value: []filter{
			{Field: "updated_at", Operator: ">", Value: from.Add(-dayMargin).Unix()},
			{Field: "updated_at", Operator: "<", Value: until.Add(dayMargin).Unix()},
		}}
	}
	// Newest first, so that the read ends at the first contact changed before its start. One changed
	// while the pages are read moves to the front, behind the cursor: its change is then after the
	// window's end, and the next window reads it.
	body := search{Query: query, Sort: map[string]string{"field": "updated_at", "order": "descending"}, Pagination: map[string]any{"per_page": pageSize}}
	cursor := string(req.GetCheckpoint())
	if cursor != "" {
		body.Pagination["starting_after"] = cursor
	}
	var page struct {
		Data  []contact `exchange:"required"`
		Pages struct {
			Next struct {
				StartingAfter string `json:"starting_after"`
			}
		}
	}
	_, issue, err := a.call(ctx, req.GetAccount().GetCredentials().GetValues(), http.MethodPost, "/contacts/search", body, &page)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	next := page.Pages.Next.StartingAfter
	if next != "" && next == cursor {
		return nil, errResponse
	}
	out := &v1.ReadImportPageResponse{Checkpoint: []byte(next), Complete: next == ""}
	for _, row := range page.Data {
		if row.ID == "" {
			return nil, errResponse
		}
		changed := time.Unix(row.UpdatedAt, 0)
		// The rest of this page and every later one are older still.
		if !from.IsZero() && changed.Before(from) {
			out.Checkpoint, out.Complete = nil, true
			break
		}
		if !row.person() || !until.IsZero() && !changed.Before(until) {
			continue
		}
		if row.Email == "" && row.Phone == "" {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
				ExternalId: row.ID, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
			}}})
			continue
		}
		first, last := row.names()
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: row.ID, Email: row.Email, Phone: phonenumber.Pick(row.Phone), FirstName: first, LastName: last, Locale: row.Language,
			Properties:        map[string]*structpb.Value{"custom.role": structpb.NewStringValue(row.Role)},
			EmailSubscription: row.subscription(),
		}}})
	}
	return out, nil
}
