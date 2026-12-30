package usedesk

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// The kinds of a reference.
	opened = "opened"
	closed = "closed"

	fromClient = "client"
)

// The statuses of a ticket that the adapter tells apart.
const (
	statusSolved  = "2"
	statusClosed  = "3"
	statusDeleted = "4"
	statusSpam    = "7"
	statusMailing = "9"
	statusMerged  = "10"
)

var ticketActions = map[string]string{opened: "Ticket Opened", closed: "Ticket Closed"}

// done is a ticket that is solved. Usedesk may later move a solved one to Closed, which is not another
// closing.
func done(status json.Number) bool { return status == statusSolved || status == statusClosed }

// unasked is a ticket that is no request of a client: spam, a mailing, or one deleted or merged into another.
func unasked(status json.Number) bool {
	switch status {
	case statusDeleted, statusSpam, statusMailing, statusMerged:
		return true
	}
	return false
}

// change is one entry of a ticket's history, sent as trigger when it is made.
type change struct {
	ID       json.Number
	TicketID json.Number `json:"ticket_id"`
	Old      json.Number `json:"old_status"`
	New      json.Number `json:"new_status"`
	At       string      `json:"changed_at"`
}

// closes says whether the change closed a client's ticket. Spam, or a ticket merged into another, that is moved to
// Closed is not one.
func (c change) closes() bool { return done(c.New) && !done(c.Old) && !unasked(c.Old) }

// text is a string, or a number read as one. Anything else is empty.
type text string

func (t *text) UnmarshalJSON(raw []byte) error {
	var number json.Number
	if json.Unmarshal(raw, (*string)(t)) != nil && json.Unmarshal(raw, &number) == nil {
		*t = text(number)
	}
	return nil
}

// notice is the part of a webhook the adapter reads. It has more, the text of a message and the client
// among it, and none of that is read.
type notice struct {
	// Secret is the application id, which may be a number.
	Secret text
	Ping   json.RawMessage
	Ticket *struct {
		ID     json.Number
		Status json.Number `json:"status_id"`
	}
	Trigger *change
}

// ticketFacts name the entry of the ticket's history that closed it.
type ticketFacts struct {
	Change string `json:"c,omitempty"`
}

func outcome(value v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: value}
}

// VerifyCallback checks the application id and names the ticket. Usedesk signs nothing, so only ids are
// taken from the body, and the ticket is read from the account.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var said notice
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &said) != nil {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	expected := req.GetSettings()[applicationSetting]
	authentic := expected != "" && subtle.ConstantTimeCompare([]byte(said.Secret), []byte(expected)) == 1
	// Usedesk posts a ping when the address is saved, and takes the address only with a success. It holds
	// nothing to act on, so it is taken without the application id too, and refused with a wrong one.
	if len(said.Ping) != 0 && said.Ticket == nil && said.Trigger == nil && (said.Secret == "" || authentic) {
		// Without events a caller takes a verified answer only as a challenge.
		reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
		reply.Result = &v1.VerifyCallbackResponse_Challenge{Challenge: taken()}
		return reply, nil
	}
	if !authentic {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	reference := &v1.NotificationReference{}
	var facts ticketFacts
	switch {
	case said.Ticket != nil && !unasked(said.Ticket.Status):
		reference.Kind, reference.Id = opened, idOf(said.Ticket.ID)
		reference.DeliveryId = reference.Id + ":" + opened
	case said.Trigger != nil && said.Trigger.closes():
		facts.Change = idOf(said.Trigger.ID)
		if facts.Change == "" {
			return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		reference.Kind, reference.Id = closed, idOf(said.Trigger.TicketID)
		reference.DeliveryId = reference.Id + ":" + closed + ":" + facts.Change
	default:
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	if reference.Id == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	var err error
	if reference.Facts, err = json.Marshal(facts); err != nil {
		return nil, errResponse
	}
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
		NotificationReferences: []*v1.NotificationReference{reference},
	}}
	reply.Acknowledgement = taken()
	return reply, nil
}

func taken() *v1.CallbackChallenge {
	return &v1.CallbackChallenge{StatusCode: http.StatusOK, Body: []byte("ok"), ContentType: "text/plain"}
}

// ticket is the part of a ticket the adapter reads. Neither its subject nor any text of it is.
type ticket struct {
	ID        json.Number
	Status    json.Number `json:"status_id"`
	ClientID  json.Number `json:"client_id"`
	CompanyID json.Number `json:"company_id"`
	Published string      `json:"published_at"`
	thread
}

// thread are the messages of a ticket and its history.
type thread struct {
	Comments []struct {
		ID   json.Number
		From string
	}
	Changes []change
}

// ticketAnswer has the thread in the ticket or beside it: the sample of Usedesk's documentation, which lacks a
// bracket, reads both ways.
type ticketAnswer struct {
	Ticket ticket `exchange:"required"`
	thread
}

func (a ticketAnswer) whole() ticket {
	said := a.Ticket
	if said.Comments == nil {
		said.Comments = a.Comments
	}
	if said.Changes == nil {
		said.Changes = a.Changes
	}
	return said
}

// startedByTeam says whether the first message is not the client's. The order of the messages is not
// documented, so the first is the one with the least id.
func (t ticket) startedByTeam() bool {
	var least int64
	var from string
	for _, comment := range t.Comments {
		if id, err := comment.ID.Int64(); err == nil && (least == 0 || id < least) {
			least, from = id, comment.From
		}
	}
	return from != "" && from != fromClient
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}

func skipped(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

// unread answers a record Usedesk did not give.
func unread(issue *v1.Issue) *v1.ResolveNotificationResponse {
	switch issue.GetErrorCode() {
	case unknownTicket, unknownClient:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND)
	case accessError:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED)
	default:
		return &v1.ResolveNotificationResponse{Issue: issue}
	}
}

// ResolveNotification reads the ticket and its client. The person is named by email, and by phone only
// without one: an id of Usedesk's could be taken for one of the caller's own.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	action, known := ticketActions[reference.GetKind()]
	var facts ticketFacts
	if !known || reference.GetDeliveryId() == "" || idOf(json.Number(reference.GetId())) != reference.GetId() ||
		json.Unmarshal(reference.GetFacts(), &facts) != nil || reference.GetKind() == closed && facts.Change == "" {
		return nil, errResponse
	}
	var found ticketAnswer
	answer, err := a.call(ctx, req.GetAccount().GetCredentials().GetValues(), "ticket", map[string]string{"ticket_id": reference.GetId()}, &found)
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return unread(answer.Issue), nil
	}
	said := found.whole()
	if idOf(said.ID) != reference.GetId() {
		return nil, errResponse
	}
	// The secret key was replaced by one of another account.
	if idOf(said.CompanyID) != req.GetAccount().GetId() {
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	happened := said.Published
	if reference.GetKind() == closed {
		// An answer without the history must not pass for one without the closing.
		if said.Changes == nil {
			return nil, errResponse
		}
		happened = ""
		for _, entry := range said.Changes {
			if idOf(entry.ID) == facts.Change && entry.closes() {
				happened = entry.At
			}
		}
		if happened == "" {
			return skipped("the ticket's history has no such closing"), nil
		}
	}
	// Usedesk writes a time in UTC and says no zone.
	at, err := time.Parse(time.DateTime, happened)
	if err != nil {
		return nil, errResponse
	}
	person := idOf(said.ClientID)
	switch {
	case unasked(said.Status):
		return skipped("the ticket is spam, a mailing, deleted or merged into another"), nil
	case said.startedByTeam():
		return skipped("the ticket was not started by a client"), nil
	case person == "":
		return skipped("the ticket has no client"), nil
	}
	who, answer, err := a.client(ctx, req.GetAccount().GetCredentials().GetValues(), person)
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return unread(answer.Issue), nil
	}
	email := who.email()
	var phone string
	if email == "" {
		phone = who.phone()
	}
	switch {
	case who.spam():
		return skipped("the ticket's client is marked as spam"), nil
	case email == "" && phone == "":
		return skipped("the ticket's client has no email address or phone number"), nil
	}
	first, last := namesOf(who.Name)
	city, country := who.place()
	traits := map[string]string{}
	for name, value := range map[string]string{"email": email, "phone": phone, "firstName": first, "lastName": last, "city": city, "country": country} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(map[string]string{"ticketId": reference.GetId()})
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	id, occurred := reference.GetDeliveryId(), timestamppb.New(at)
	return operations(
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: occurred, Phone: phone,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: occurred, Phone: phone,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
		},
	), nil
}
