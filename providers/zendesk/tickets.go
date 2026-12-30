package zendesk

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	opened = "opened"
	closed = "closed"
	// mergedTag is what Zendesk tags a ticket with that it closed by merging it into another.
	mergedTag = "closed_by_merge"
)

var (
	ticketActions = map[string]string{opened: "Ticket Opened", closed: "Ticket Closed"}
	objectID      = regexp.MustCompile(`^[0-9]{1,20}$`)
	signature     = webhookhmac.Scheme{
		SignatureHeader: "X-Zendesk-Webhook-Signature", Encoding: webhookhmac.Base64, Input: webhookhmac.RFC3339AndBody,
		TimestampHeader: "X-Zendesk-Webhook-Signature-Timestamp", Tolerance: 5 * time.Minute,
	}
)

// ticketFacts are what an event says of a ticket, kept in the reference: a read made later would see
// the ticket as it has become. The subject and the description are never kept, so they hold no
// personal data. The ticket is the reference's id.
type ticketFacts struct {
	Ticket    string    `json:"-"`
	Requester string    `json:"r"`
	Channel   string    `json:"c,omitempty"`
	At        time.Time `json:"t"`
}

type ticketEvent struct {
	ID     string
	Type   string
	Time   time.Time
	Detail struct {
		ID          string
		RequesterID string `json:"requester_id"`
		Tags        []string
		Via         struct{ Channel string }
	}
	// The values are of the type the event changes, so they are read only for a change of status.
	Event struct{ Current, Previous json.RawMessage }
}

// kind is opened or closed, empty for any other event. A ticket is closed when it is solved: Zendesk
// later moves a solved ticket to Closed by itself, which is not another closing. A ticket closed by a
// merge is not one either: its matter goes on in the ticket it was merged into.
func (e ticketEvent) kind() string {
	switch e.Type {
	case "zen:event-type:ticket.created":
		return opened
	case "zen:event-type:ticket.status_changed":
		var current, previous string
		if json.Unmarshal(e.Event.Current, &current) != nil {
			return ""
		}
		_ = json.Unmarshal(e.Event.Previous, &previous)
		done := func(status string) bool {
			return strings.EqualFold(status, "SOLVED") || strings.EqualFold(status, "CLOSED")
		}
		if done(current) && !done(previous) && !slices.Contains(e.Detail.Tags, mergedTag) {
			return closed
		}
	}
	return ""
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !signature.Verify(req, req.GetSettings()[signingSetting], a.now()) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var event ticketEvent
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &event) != nil || event.Type == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kind := event.kind()
	if kind == "" || event.Detail.RequesterID == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	if event.ID == "" || event.Time.IsZero() || !objectID.MatchString(event.Detail.ID) || !objectID.MatchString(event.Detail.RequesterID) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	facts, err := json.Marshal(ticketFacts{
		Requester: event.Detail.RequesterID, Channel: event.Detail.Via.Channel, At: event.Time.UTC(),
	})
	if err != nil {
		return nil, errResponse
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: []*v1.NotificationReference{{Kind: kind, Id: event.Detail.ID, DeliveryId: event.ID, Facts: facts}},
		}},
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK},
	}, nil
}

func outcome(value v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: value}
}

// ResolveNotification reads who requested the ticket. The person is named by email alone: an id of
// Zendesk's could be taken for an id of the caller's own.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	action, known := ticketActions[reference.GetKind()]
	facts := ticketFacts{Ticket: reference.GetId()}
	if !known || reference.GetDeliveryId() == "" || json.Unmarshal(reference.GetFacts(), &facts) != nil ||
		!objectID.MatchString(facts.Ticket) || !objectID.MatchString(facts.Requester) {
		return nil, errResponse
	}
	s, issue, err := a.authorize(ctx, req.GetAccount().GetCredentials().GetValues(), readScope)
	if err != nil {
		return nil, err
	}
	if issue != nil {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	var found struct {
		User user `exchange:"required"`
	}
	answer, err := a.send(ctx, s, http.MethodGet, "/api/v2/users/"+facts.Requester, nil, nil, &found)
	if err != nil {
		return nil, err
	}
	switch answer.Status {
	case http.StatusNotFound:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	case http.StatusForbidden:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	default:
		if answer.Issue != nil {
			return &v1.ResolveNotificationResponse{Issue: answer.Issue}, nil
		}
	}
	requester := found.User
	switch {
	case !requester.Active:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	case requester.Role != endUser:
		return skipped("the ticket's requester is not an end user"), nil
	case requester.Suspended:
		return skipped("the ticket's requester is suspended"), nil
	case requester.Email == "":
		return skipped("the ticket's requester has no email address"), nil
	}
	first, last := requester.names()
	traits := map[string]string{"email": requester.Email}
	for name, value := range map[string]string{"firstName": first, "lastName": last} {
		if value != "" {
			traits[name] = value
		}
	}
	properties := map[string]string{"ticketId": facts.Ticket}
	if facts.Channel != "" {
		properties["channel"] = facts.Channel
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	id, at := reference.GetDeliveryId(), timestamppb.New(facts.At)
	return operations(
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: at,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: at,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
		},
	), nil
}

func skipped(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}
