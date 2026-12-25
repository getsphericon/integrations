package teachable

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
)

// ResolveNotification reads the record a delivery named: a transaction becomes the order as it
// stands, and an enrollment a fact of its own time.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	var said facts
	if json.Unmarshal(reference.GetFacts(), &said) != nil {
		return nil, errResponse
	}
	first, second, _ := strings.Cut(reference.GetId(), ":")
	switch reference.GetKind() {
	case transactionKind:
		if !recordID.MatchString(first) || said.User <= 0 {
			return nil, errResponse
		}
	case enrollmentKind, completionKind:
		if !recordID.MatchString(first) || !recordID.MatchString(second) {
			return nil, errResponse
		}
	default:
		return nil, errResponse
	}
	key, ok := keyOf(req.GetCredentials())
	if !ok {
		return &v1.ResolveNotificationResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	owner, issue, err := a.bound(ctx, key, req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	if reference.GetKind() == transactionKind {
		return a.resolveTransaction(ctx, key, owner, first, said)
	}
	course, _ := strconv.ParseInt(first, 10, 64)
	person, err := strconv.ParseInt(second, 10, 64)
	if err != nil {
		return nil, errResponse
	}
	return a.resolveEnrollment(ctx, key, owner, reference.GetKind(), course, person, said)
}

func notFound() *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{
		Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND,
	}}
}

// find looks for the transaction among its user's, as none is read alone.
func (a *Adapter) find(ctx context.Context, key, id string, person int64) (*transaction, v1.CheckIssue, error) {
	for number := 1; number <= 25; number++ {
		var page transactionPage
		_, issue, err := a.get(ctx, key, "/v1/transactions", url.Values{
			"user_id": {strconv.FormatInt(person, 10)}, "page": {strconv.Itoa(number)}, "per": {"20"},
		}, &page)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		for _, row := range page.Transactions {
			if strconv.FormatInt(row.ID, 10) == id && row.UserID == person {
				return &row, issue, nil
			}
		}
		if len(page.Transactions) == 0 || number >= page.Meta.NumberOfPages {
			break
		}
	}
	return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

func (a *Adapter) resolveTransaction(ctx context.Context, key string, owner *user, id string, said facts) (*v1.ResolveNotificationResponse, error) {
	row, issue, err := a.find(ctx, key, id, said.User)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	// The list is behind the webhook for a while.
	if (row == nil || (said.Refund && row.Refunded == 0)) && said.recent() {
		return later(), nil
	}
	if row == nil {
		return notFound(), nil
	}
	if !row.paid() {
		return billing.Ignore("the transaction was not paid"), nil
	}
	if row.unfit() != 0 {
		return billing.Ignore("the transaction cannot be recorded"), nil
	}
	read := a.catalog(key, owner)
	buyer, issue, err := read.user(ctx, row.UserID)
	switch {
	case err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	case buyer == nil:
		return notFound(), nil
	case buyer.Email == "":
		return billing.Ignore("the user has no email address"), nil
	}
	order, issue, err := read.order(ctx, *row, buyer)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Order{Order: order}}}},
	}}, nil
}

// recent tells whether the event is new enough for a read to be behind it.
func (f facts) recent() bool { return !f.At.IsZero() && time.Since(f.At) < readDelay }

func later() *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE}
}

func (a *Adapter) resolveEnrollment(ctx context.Context, key string, owner *user, kind string, course, person int64, said facts) (*v1.ResolveNotificationResponse, error) {
	found, issue, err := a.catalog(key, owner).user(ctx, person)
	absent := func() *v1.ResolveNotificationResponse {
		if said.recent() {
			return later()
		}
		return notFound()
	}
	switch {
	case err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	case found == nil:
		return absent(), nil
	case found.Email == "":
		return billing.Ignore("the user has no email address"), nil
	}
	for _, row := range found.Courses {
		if row.CourseID != course {
			continue
		}
		id := strconv.FormatInt(course, 10) + ":" + strconv.FormatInt(person, 10)
		properties := map[string]any{"courseId": strconv.FormatInt(course, 10)}
		if row.CourseName != "" {
			properties["courseName"] = row.CourseName
		}
		fact := billing.Fact{Email: found.Email, Name: found.Name, Properties: properties}
		if kind == completionKind {
			at, ok := moment(row.CompletedAt)
			if !ok {
				if said.recent() {
					return later(), nil
				}
				return billing.Ignore("the course is not completed"), nil
			}
			fact.ID, fact.At, fact.Action = "course_completed:"+id, at, "Course Completed"
			return billing.Record(fact)
		}
		at, ok := moment(row.EnrolledAt)
		if !row.Active || !ok {
			return billing.Ignore("the user is not enrolled in the course"), nil
		}
		// One who is enrolled again is enrolled anew.
		fact.ID, fact.At, fact.Action = "course_enrolled:"+id+":"+strconv.FormatInt(at.Unix(), 10), at, "Course Enrolled"
		return billing.Record(fact)
	}
	return absent(), nil
}
