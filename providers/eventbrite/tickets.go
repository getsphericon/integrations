package eventbrite

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	purchased = "Ticket Purchased"
	cancelled = "Ticket Canceled"
	attended  = "Event Attended"
)

// attendee is the holder of one ticket, with what an expansion adds. The answers to the questions are
// never read.
type attendee struct {
	ID          string
	Created     time.Time
	Changed     time.Time
	EventID     string `json:"event_id"`
	OrderID     string `json:"order_id"`
	TicketClass string `json:"ticket_class_name"`
	CheckedIn   bool   `json:"checked_in"`
	Cancelled   bool
	Refunded    bool
	Status      string
	Profile     person
	Barcodes    []struct {
		Status  string
		Changed time.Time
	}
	Order *order
	Event *event
}

type person struct {
	Email string
	First string `json:"first_name"`
	Last  string `json:"last_name"`
}

// order is a purchase of one buyer, who may hold several tickets.
type order struct {
	person
	ID        string
	Created   time.Time
	Status    string
	Event     *event
	Attendees []attendee
}

type event struct {
	ID             string
	OrganizationID string `json:"organization_id"`
	Name           struct{ Text string }
	Start          struct{ UTC time.Time }
	End            struct{ UTC time.Time }
}

// noAnswer is what Eventbrite writes where the buyer gave nothing about a guest.
const noAnswer = "Info Requested"

// address is the one on the ticket, or else the buyer's, empty when neither is one.
func (p attendee) address() string {
	switch {
	case strings.Contains(p.Profile.Email, "@"):
		return p.Profile.Email
	case p.Order != nil && strings.Contains(p.Order.Email, "@"):
		return p.Order.Email
	}
	return ""
}

// canceled tells whether the ticket was given back. Its refunded flag alone does not: a ticket refunded
// in part stays valid.
func (p attendee) canceled() bool {
	switch strings.ToLower(p.Status) {
	case "not attending", "deleted":
		return true
	}
	for _, code := range p.Barcodes {
		if code.Status == "refunded" {
			return true
		}
	}
	return p.Cancelled
}

// takesPart tells whether the ticket is one its holder has: paid or free, and not given back.
func (p attendee) takesPart() bool {
	if p.canceled() || strings.EqualFold(p.Status, "unpaid") {
		return false
	}
	if p.Order != nil {
		switch strings.ToLower(p.Order.Status) {
		case "started", "pending", "abandoned":
			return false
		}
	}
	return true
}

// checkIn is when the holder was first let in, zero when they were not.
func (p attendee) checkIn() time.Time {
	var at time.Time
	for _, code := range p.Barcodes {
		if code.Status == "used" && !code.Changed.IsZero() && (at.IsZero() || code.Changed.Before(at)) {
			at = code.Changed
		}
	}
	if at.IsZero() && p.CheckedIn {
		return p.Changed
	}
	return at
}

// names are the holder's. A buyer often fills their own address in for every guest, so the tickets of
// the buyer's address are all the buyer's.
func (p attendee) names() person {
	if p.Order != nil && strings.EqualFold(p.Order.Email, p.address()) {
		return p.Order.person
	}
	who := p.Profile
	if who.First == noAnswer {
		who.First = ""
	}
	if who.Last == noAnswer {
		who.Last = ""
	}
	return who
}

// digest stands for an address in an id.
func digest(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(email)))
	return hex.EncodeToString(sum[:16])
}

// track is one occurrence of one person of an order: the tickets of one address count once, so the id
// names the order and the address, not the ticket.
func (p attendee) track(kind, action string, at time.Time) (*v1.EventSourceResult, error) {
	properties := map[string]string{"orderId": p.OrderID, "attendeeId": p.ID, "eventId": p.EventID}
	if p.TicketClass != "" {
		properties["ticketClassName"] = p.TicketClass
	}
	if p.Event != nil {
		if p.Event.Name.Text != "" {
			properties["eventName"] = p.Event.Name.Text
		}
		for name, value := range map[string]time.Time{"startTime": p.Event.Start.UTC, "endTime": p.Event.End.UTC} {
			if !value.IsZero() {
				properties[name] = value.UTC().Format(time.RFC3339)
			}
		}
	}
	recorded, err := json.Marshal(properties)
	if err != nil {
		return nil, errResponse
	}
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: "eventbrite-" + p.OrderID + "-" + digest(p.address()) + "-" + kind,
		OccurredAt: timestamppb.New(at), Email: p.address(),
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
	}, nil
}

// operations are the claim of who the person is and what happened.
func (p attendee) operations(kind, action string, at time.Time) ([]*v1.EventSourceResult, error) {
	who := p.names()
	traits := map[string]string{"email": p.address()}
	for name, value := range map[string]string{"firstName": who.First, "lastName": who.Last} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	track, trackErr := p.track(kind, action, at)
	if cmp.Or(claimErr, trackErr) != nil || at.IsZero() {
		return nil, errResponse
	}
	return []*v1.EventSourceResult{{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: track.MessageId, OccurredAt: track.OccurredAt, Email: track.Email,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
	}, track}, nil
}

// position is the page an import stands at.
type position struct {
	Continuation string `json:"c,omitempty"`
	// Restarted says the read began again, after Eventbrite refused a continuation.
	Restarted bool `json:"r,omitempty"`
}

type attendeePage struct {
	Attendees  []attendee `exchange:"required"`
	Pagination pagination
}

// ReadImportPage reads one page of the organization's attendees: as people, or as what happened to them.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	var at position
	if len(req.GetCheckpoint()) != 0 && json.Unmarshal(req.GetCheckpoint(), &at) != nil {
		return nil, errResponse
	}
	people := req.GetStreamId() == attendeesStream
	window := req.GetWindow()
	var from, until, end time.Time
	for _, bound := range []struct {
		value string
		into  *time.Time
	}{{window.GetUpdatedFrom(), &from}, {window.GetUpdatedUntil(), &until}, {window.GetOccurredBefore(), &end}} {
		if bound.value != "" {
			parsed, err := time.Parse(time.RFC3339, bound.value)
			if err != nil {
				return nil, errResponse
			}
			*bound.into = parsed
		}
	}
	token, issue, err := a.bound(ctx, req.GetAccount().GetCredentials().GetValues(), req.GetAccount().GetId())
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	query := continued(at.Continuation)
	query.Set("expand", "order")
	if !people {
		query.Set("expand", "order,event")
	}
	if !from.IsZero() {
		query.Set("changed_since", from.UTC().Format("2006-01-02T15:04:05Z"))
	}
	var page attendeePage
	// The bound account is one of the token's organizations, so it is safe in a path.
	got, err := a.call(ctx, token, http.MethodGet, "/organizations/"+req.GetAccount().GetId()+"/attendees/", query, nil, &page)
	if err == nil && got.Issue != nil && errorName(got) == badContinuation {
		// Once: a continuation refused again would start the read over for ever.
		if at.Restarted {
			return nil, errResponse
		}
		checkpoint, err := json.Marshal(position{Restarted: true})
		if err != nil {
			return nil, errResponse
		}
		return &v1.ReadImportPageResponse{Checkpoint: checkpoint}, nil
	}
	if err != nil || got.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: got.Issue}, err
	}
	reply := &v1.ReadImportPageResponse{}
	seen := map[string]bool{}
	// once tells whether the key is new to the page: the tickets of one address give one record.
	once := func(key string) bool {
		if seen[key] {
			return false
		}
		seen[key] = true
		return true
	}
	for _, one := range page.Attendees {
		changed := !one.Changed.IsZero()
		if (changed && !from.IsZero() && one.Changed.Before(from)) || (changed && !until.IsZero() && !one.Changed.Before(until)) ||
			!one.takesPart() {
			continue
		}
		if one.address() == "" || !objectID.MatchString(one.OrderID) || (!people && one.Created.IsZero()) {
			reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
				Skipped: &v1.SkippedRecord{ExternalId: one.ID, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID},
			}})
			continue
		}
		if people {
			if id := digest(one.address()); once(id) {
				who := one.names()
				reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
					ExternalId: id, Email: one.address(), FirstName: who.First, LastName: who.Last,
				}}})
			}
			continue
		}
		for _, what := range []struct {
			kind, action string
			at           time.Time
		}{{"purchased", purchased, one.Created}, {"attended", attended, one.checkIn()}} {
			if what.at.IsZero() || (!end.IsZero() && !what.at.Before(end)) {
				continue
			}
			track, err := one.track(what.kind, what.action, what.at)
			if err != nil {
				return nil, err
			}
			if once(track.GetMessageId()) {
				reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: track}})
			}
		}
	}
	next, err := page.Pagination.next(at.Continuation)
	if err != nil {
		return nil, err
	}
	if next == "" {
		reply.Complete = true
		return reply, nil
	}
	if reply.Checkpoint, err = json.Marshal(position{next, at.Restarted}); err != nil {
		return nil, errResponse
	}
	return reply, nil
}

// canceledBy is what to report of an address's tickets: nothing while one of them is still held.
func canceledBy(tickets []attendee) ([]*v1.EventSourceResult, error) {
	if slices.ContainsFunc(tickets, attendee.takesPart) {
		return nil, nil
	}
	var last *attendee
	for i := range tickets {
		if one := &tickets[i]; one.canceled() && (last == nil || one.Changed.After(last.Changed)) {
			last = one
		}
	}
	if last == nil {
		return nil, nil
	}
	return last.operations("canceled", cancelled, last.Changed)
}
