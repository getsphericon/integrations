package intercom

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	opened       = "opened"
	closed       = "closed"
	conversation = "conversation"
	ticket       = "ticket"
)

var (
	// A conversation and a ticket have facts of their own: a conversation turned into a ticket is opened
	// as each.
	actions = map[string]map[string]string{
		conversation: {opened: "Conversation Opened", closed: "Conversation Closed"},
		ticket:       {opened: "Ticket Opened", closed: "Ticket Closed"},
	}
	idProperties = map[string]string{conversation: "conversationId", ticket: "ticketId"}
	// Intercom fires no conversation topic for a ticket.
	topics = map[string]struct{ kind, object string }{
		"conversation.user.created": {opened, conversation},
		"conversation.admin.closed": {closed, conversation},
		"ticket.created":            {opened, ticket},
		"ticket.closed":             {closed, ticket},
	}
	objectID = regexp.MustCompile(`^[0-9a-zA-Z]{1,64}$`)
	// Intercom signs the body alone and sends no time beside it. The body's created_at is signed with
	// it, and a replay is held off by the notification's id.
	signature = webhookhmac.Scheme{SignatureHeader: "X-Hub-Signature", Prefix: "sha1=", Hash: webhookhmac.SHA1}
)

// facts are what a notification says, kept in the reference. No title, subject or message is kept, so
// they hold no personal data. The conversation or ticket is the reference's id.
type facts struct {
	Object  string    `json:"o"`
	ID      string    `json:"-"`
	Contact string    `json:"p"`
	Channel string    `json:"c,omitempty"`
	At      time.Time `json:"t"`
}

// item is the part of a conversation or a ticket the adapter reads.
type item struct {
	ID       string
	Category string
	Contacts struct{ Contacts []struct{ ID string } }
	Source   struct {
		Type   string
		Author struct{ Type, ID string }
	}
}

// person is the one contact of the item, empty when it names none or several.
func (i item) person() string {
	switch contacts := i.Contacts.Contacts; {
	case len(contacts) == 1:
		return contacts[0].ID
	case len(contacts) == 0 && (i.Source.Author.Type == "user" || i.Source.Author.Type == "lead"):
		return i.Source.Author.ID
	default:
		return ""
	}
}

type notification struct {
	ID        string
	Topic     string
	CreatedAt int64 `json:"created_at"`
	Data      struct{ Item json.RawMessage }
}

func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Intercom checks an address with an unsigned HEAD request before it saves it.
	if req.GetMethod() == http.MethodHead {
		return &v1.VerifyCallbackResponse{
			Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
			Result:  &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{StatusCode: http.StatusOK}},
		}, nil
	}
	if !signature.Verify(req, req.GetSettings()[clientSecretSetting], time.Time{}) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var note notification
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &note) != nil || note.Topic == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// The test ping and every topic the adapter does not report.
	topic, known := topics[note.Topic]
	if !known {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	raw := note.Data.Item
	if topic.object == ticket {
		// A closed ticket is nested one level down.
		var nested struct{ Ticket json.RawMessage }
		if json.Unmarshal(raw, &nested) == nil && len(nested.Ticket) != 0 {
			raw = nested.Ticket
		}
	}
	var object item
	if json.Unmarshal(raw, &object) != nil || note.ID == "" || note.CreatedAt <= 0 || !objectID.MatchString(object.ID) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// A back-office or tracker ticket is the team's own work.
	if topic.object == ticket && object.Category != "" && object.Category != "Customer" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	events := &v1.BusinessEvents{}
	if person := object.person(); objectID.MatchString(person) {
		recorded, err := json.Marshal(facts{
			Object: topic.object, Contact: person, Channel: object.Source.Type, At: time.Unix(note.CreatedAt, 0).UTC(),
		})
		if err != nil {
			return nil, errResponse
		}
		events.NotificationReferences = []*v1.NotificationReference{{Kind: topic.kind, Id: object.ID, DeliveryId: note.ID, Facts: recorded}}
	} else {
		events.DeliveryId = note.ID
		events.Operations = []*v1.EventSourceResult{ignore("the " + topic.object + " names no one person")}
	}
	return &v1.VerifyCallbackResponse{
		Outcome:         v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result:          &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events},
		Acknowledgement: &v1.CallbackChallenge{StatusCode: http.StatusOK},
	}, nil
}

func outcome(value v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: value}
}

// ResolveNotification reads the contact. The person is named by email alone: an id of Intercom's
// could be taken for an id of the caller's own.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	said := facts{ID: reference.GetId()}
	if reference.GetDeliveryId() == "" || json.Unmarshal(reference.GetFacts(), &said) != nil ||
		!objectID.MatchString(said.ID) || !objectID.MatchString(said.Contact) {
		return nil, errResponse
	}
	action, known := actions[said.Object][reference.GetKind()]
	if !known {
		return nil, errResponse
	}
	var person contact
	status, issue, err := a.call(ctx, req.GetAccount().GetCredentials().GetValues(), http.MethodGet, "/contacts/"+said.Contact, nil, &person)
	if err != nil {
		return nil, err
	}
	switch status {
	// A contact merged into another is gone.
	case http.StatusNotFound, http.StatusGone:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	case http.StatusForbidden:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	default:
		if issue != nil {
			return &v1.ResolveNotificationResponse{Issue: issue}, nil
		}
	}
	if !person.person() || person.Email == "" {
		return operations(ignore("the " + said.Object + "'s contact has no email address")), nil
	}
	first, last := person.names()
	traits := map[string]string{"email": person.Email}
	for name, value := range map[string]string{"firstName": first, "lastName": last} {
		if value != "" {
			traits[name] = value
		}
	}
	properties := map[string]string{idProperties[said.Object]: said.ID}
	if said.Channel != "" {
		properties["channel"] = said.Channel
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	id, at := reference.GetDeliveryId(), timestamppb.New(said.At)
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

func ignore(reason string) *v1.EventSourceResult {
	return &v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}
