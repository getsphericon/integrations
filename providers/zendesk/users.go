package zendesk

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
)

const (
	pageSize = 500
	endUser  = "end-user"
	// exportLag is the latest stretch the export leaves out, so it takes no later start.
	exportLag = 90 * time.Second
)

type user struct {
	ID        int64
	Name      string
	Email     string
	Phone     string
	Locale    string
	Role      string
	Active    bool
	Suspended bool
	UpdatedAt time.Time `json:"updated_at"`
}

// names splits the one name Zendesk keeps at its first space.
func (u user) names() (first, last string) {
	first, last, _ = strings.Cut(strings.TrimSpace(u.Name), " ")
	return first, strings.TrimSpace(last)
}

// ReadImportPage reads the incremental export of users. The export takes the start of a period and no
// end, so users changed at or after a window's end are left for the next one.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	var from, until time.Time
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		var fromErr, untilErr error
		from, fromErr = time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		until, untilErr = time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		if fromErr != nil || untilErr != nil || !from.Before(until) {
			return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
		}
	}
	query := url.Values{"per_page": {strconv.Itoa(pageSize)}}
	cursor := string(req.GetCheckpoint())
	switch {
	case cursor != "":
		query.Set("cursor", cursor)
	case from.IsZero():
		query.Set("start_time", "0")
	default:
		if latest := a.now().Add(-exportLag); from.After(latest) {
			from = latest
		}
		query.Set("start_time", strconv.FormatInt(from.Unix(), 10))
	}
	s, issue, err := a.authorize(ctx, req.GetAccount().GetCredentials().GetValues(), readScope)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	var page struct {
		Users       []user
		AfterCursor string `json:"after_cursor"`
		// The documentation does not say how an empty list is answered, so this is required instead.
		EndOfStream *bool `json:"end_of_stream" exchange:"required"`
	}
	answer, err := a.send(ctx, s, http.MethodGet, "/api/v2/incremental/users/cursor", query, nil, &page)
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: answer.Issue}, nil
	}
	out := &v1.ReadImportPageResponse{Complete: *page.EndOfStream}
	if !*page.EndOfStream {
		if page.AfterCursor == "" || page.AfterCursor == cursor {
			return nil, errResponse
		}
		out.Checkpoint = []byte(page.AfterCursor)
	}
	for _, row := range page.Users {
		if row.ID <= 0 {
			return nil, errResponse
		}
		if row.Role != endUser || !row.Active || row.Suspended || !until.IsZero() && !row.UpdatedAt.Before(until) {
			continue
		}
		if row.Email == "" && row.Phone == "" {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
				ExternalId: strconv.FormatInt(row.ID, 10), Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
			}}})
			continue
		}
		first, last := row.names()
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: strconv.FormatInt(row.ID, 10), Email: row.Email, Phone: phonenumber.Pick(row.Phone),
			FirstName: first, LastName: last, Locale: row.Locale,
		}}})
	}
	return out, nil
}
