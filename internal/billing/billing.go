// Package billing is what the adapters of billing services share, so that one automation works over
// any of them.
package billing

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The kinds of a reference.
const (
	Started      = "started"
	Changed      = "changed"
	Cancellation = "cancellation"
	Canceled     = "canceled"
	TrialEnding  = "trial_ending"
	Paid         = "paid"
	Failed       = "failed"
)

var actions = map[string]string{
	Started:      "Subscription Started",
	Changed:      "Subscription Changed",
	Cancellation: "Subscription Cancellation Scheduled",
	Canceled:     "Subscription Canceled",
	TrialEnding:  "Trial End Approached",
	Paid:         "Invoice Paid",
	Failed:       "Payment Failed",
}

// Action is the name a fact of the kind is recorded as.
func Action(kind string) (string, bool) {
	action, known := actions[kind]
	return action, known
}

// StatusIssue reads the status of a billing service's answer.
func StatusIssue(status int) *v1.Issue {
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}
	case http.StatusForbidden:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED}
	case http.StatusTooManyRequests:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}
	default:
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
	}
}

// Unavailable is the answer of a connection check that found an issue.
func Unavailable(issue *v1.Issue) *v1.CheckConnectionResponse {
	access := v1.CheckState_CHECK_STATE_UNKNOWN
	switch issue.GetKind() {
	case v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED,
		v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
		access = v1.CheckState_CHECK_STATE_UNAVAILABLE
	}
	return &v1.CheckConnectionResponse{Access: access, Issue: issue}
}

// Decimal is a sum in the currency's main unit, from a count of minor units of which 10 to the power
// of digits make the main one.
func Decimal(minor int64, digits int) json.Number {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	text := strconv.FormatInt(minor, 10)
	if digits == 0 {
		return json.Number(sign + text)
	}
	text = strings.Repeat("0", max(0, digits+1-len(text))) + text
	return json.Number(sign + text[:len(text)-digits] + "." + text[len(text)-digits:])
}

// Fact is one occurrence about one person, named by email alone: an id of the service's could be
// taken for an id of the caller's own.
type Fact struct {
	ID         string
	At         time.Time
	Action     string
	Email      string
	Name       string
	Properties map[string]any
	// AsOf is set when the properties are those of the object as it was read, not as it was at At.
	AsOf time.Time
}

// Record identifies the person and tracks the fact.
func Record(fact Fact) (*v1.ResolveNotificationResponse, error) {
	traits := map[string]string{"email": fact.Email}
	if fact.Name != "" {
		traits["name"] = fact.Name
	}
	claim, err := json.Marshal(traits)
	if err != nil {
		return nil, errors.New("cannot encode the person")
	}
	recorded, err := json.Marshal(fact.Properties)
	if err != nil {
		return nil, errors.New("cannot encode the properties")
	}
	at := timestamppb.New(fact.At)
	var asOf *timestamppb.Timestamp
	if !fact.AsOf.IsZero() {
		asOf = timestamppb.New(fact.AsOf)
	}
	return operations(
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: fact.ID, OccurredAt: at,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: fact.ID, OccurredAt: at, PropertiesAsOf: asOf,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: fact.Action, PropertiesJson: recorded}},
		},
	), nil
}

// Ignore drops an occurrence and says why.
func Ignore(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}
