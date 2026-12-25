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
	issue, err := a.bound(ctx, key, req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	if reference.GetKind() == transactionKind {
		return a.resolveTransaction(ctx, key, first, said)
	}
	course, _ := strconv.ParseInt(first, 10, 64)
	person, err := strconv.ParseInt(second, 10, 64)
	if err != nil {
		return nil, errResponse
	}
	return a.resolveEnrollment(ctx, key, reference.GetKind(), course, person)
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

func (a *Adapter) resolveTransaction(ctx context.Context, key, id string, said facts) (*v1.ResolveNotificationResponse, error) {
	row, issue, err := a.find(ctx, key, id, said.User)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	// The list is behind the webhook for a while.
	if (row == nil || (said.Refund && row.Refunded == 0)) && !said.At.IsZero() && time.Since(said.At) < listingDelay {
		return &v1.ResolveNotificationResponse{Issue: v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE}, nil
	}
	if row == nil {
		return notFound(), nil
	}
	if !row.paid() {
		return billing.Ignore("the transaction was not paid"), nil
	}
	read := a.catalog(key)
	buyer, issue, err := read.user(ctx, row.UserID)
	switch {
	case err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	case buyer == nil:
		return notFound(), nil
	case buyer.Email == "":
		return billing.Ignore("the user has no email address"), nil
	}
	order, _, issue, err := read.order(ctx, *row, buyer.Email)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	if order == nil {
		return billing.Ignore("the transaction cannot be recorded"), nil
	}
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Order{Order: order}}}},
	}}, nil
}

func (a *Adapter) resolveEnrollment(ctx context.Context, key, kind string, course, person int64) (*v1.ResolveNotificationResponse, error) {
	found, issue, err := a.catalog(key).user(ctx, person)
	switch {
	case err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED:
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	case found == nil:
		return notFound(), nil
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
	return notFound(), nil
}
