package calcom

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	booked      = "Meeting Booked"
	rescheduled = "Meeting Rescheduled"
	cancelled   = "Meeting Canceled"
	missed      = "Meeting No-Show"

	created            = "BOOKING_CREATED"
	rescheduledTrigger = "BOOKING_RESCHEDULED"
	cancelledTrigger   = "BOOKING_CANCELLED"
	noShowTrigger      = "BOOKING_NO_SHOW_UPDATED"
	// A host accepted a seat on a seated booking accepted before.
	seatAcceptedTrigger = "BOOKING_SEAT_ACCEPTED"

	// The kinds of occurrence a delivery alone cannot tell.
	noShowKind    = "no-show"
	requestKind   = "reschedule-request"
	confirmedKind = "seat-confirmed"
	// smsDomain is the address Cal.com makes up for a booker who gave a phone number alone.
	smsDomain = "@sms.cal.com"
	// Each event type of a page is read by itself, so a page is small enough for a minute's 120 requests.
	pageSize = 20
)

var (
	signature  = webhookhmac.Scheme{SignatureHeader: "X-Cal-Signature-256", Encoding: webhookhmac.Hex}
	bookingUID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// attendee is one person of a booking. The answers to the booking questions and the reasons of a change
// are never read.
type attendee struct {
	Email string
	Name  string
	First string `json:"firstName"`
	Last  string `json:"lastName"`
	Phone string `json:"phoneNumber"`
}

// address is the attendee's email, empty for the made-up one of a phone booking.
func (a attendee) address() string {
	if strings.HasSuffix(strings.ToLower(a.Email), smsDomain) {
		return ""
	}
	return a.Email
}

func (a attendee) named() bool { return a.address() != "" || a.Phone != "" }

// who says whether the email of whoever canceled is the host's or an invitee's.
func who(email string, hosts []string, attendees []attendee) string {
	same := func(other string) bool { return strings.EqualFold(other, email) }
	switch {
	case email == "":
		return ""
	case slices.ContainsFunc(hosts, same):
		return "host"
	case slices.ContainsFunc(attendees, func(a attendee) bool { return same(a.Email) }):
		return "invitee"
	}
	return ""
}

// booker is the one who booked, the others of the list being guests they named.
func booker(attendees []attendee, email string) []attendee {
	if len(attendees) == 0 {
		return nil
	}
	i := max(0, slices.IndexFunc(attendees, func(a attendee) bool { return strings.EqualFold(a.Email, email) }))
	return attendees[i : i+1]
}

type meeting struct {
	eventTypeID   int64
	eventTypeName string
	start, end    time.Time
	canceledBy    string
}

// bookingID names that a booking was made, whether as a new one or by rescheduling, which a webhook and
// the import do not always tell alike.
func bookingID(uid string) string { return "calcom-" + uid + "-booked" }

// seatID tells the people of a seated booking apart, who share its uid. seat is empty for the one
// booker of any other booking.
func seatID(id, seat string) string {
	if seat == "" {
		return id
	}
	return id + "-" + seat
}

func (m meeting) track(id, action string, person attendee, at time.Time) (*v1.EventSourceResult, error) {
	properties := map[string]string{}
	if m.eventTypeID > 0 {
		properties["eventTypeId"] = strconv.FormatInt(m.eventTypeID, 10)
	}
	if m.eventTypeName != "" {
		properties["eventTypeName"] = m.eventTypeName
	}
	if action == cancelled && m.canceledBy != "" {
		properties["canceledBy"] = m.canceledBy
	}
	for name, value := range map[string]time.Time{"startTime": m.start, "endTime": m.end} {
		if !value.IsZero() {
			properties[name] = value.UTC().Format(time.RFC3339)
		}
	}
	recorded, err := json.Marshal(properties)
	if err != nil {
		return nil, errResponse
	}
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: timestamppb.New(at),
		Email: person.address(), Phone: person.Phone,
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
	}, nil
}

// operations are the claim of who the person is and what happened.
func (m meeting) operations(id, action string, person attendee, at time.Time) ([]*v1.EventSourceResult, error) {
	first, family := person.First, person.Last
	if first == "" && family == "" {
		first, family, _ = strings.Cut(strings.TrimSpace(person.Name), " ")
	}
	traits := map[string]string{}
	for name, value := range map[string]string{
		"email": person.address(), "phone": person.Phone, "firstName": first, "lastName": strings.TrimSpace(family),
	} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	track, trackErr := m.track(id, action, person, at)
	if cmp.Or(claimErr, trackErr) != nil {
		return nil, errResponse
	}
	return []*v1.EventSourceResult{{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: track.MessageId, OccurredAt: track.OccurredAt,
		Email: track.Email, Phone: track.Phone,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
	}, track}, nil
}

func outcome(value v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: value}
}

func verified(events *v1.BusinessEvents) *v1.VerifyCallbackResponse {
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK}
	return reply
}

func ignored(reason string) *v1.VerifyCallbackResponse {
	return verified(&v1.BusinessEvents{Operations: []*v1.EventSourceResult{
		{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}},
	}})
}

type delivery struct {
	Trigger string    `json:"triggerEvent"`
	Created time.Time `json:"createdAt"`
	Payload struct {
		UID         string
		BookingUID  string    `json:"bookingUid"`
		EventTypeID int64     `json:"eventTypeId"`
		EventTitle  string    `json:"eventTitle"`
		Start       time.Time `json:"startTime"`
		End         time.Time `json:"endTime"`
		CancelledBy string    `json:"cancelledBy"`
		Request     bool      `json:"requestReschedule"`
		Seats       *int      `json:"seatsPerTimeSlot"`
		SeatID      string    `json:"attendeeSeatId"`
		From        string    `json:"rescheduleUid"`
		Organizer   struct{ Email string }
		Attendees   []json.RawMessage
		// Only the booker's address is taken from the answers.
		Responses struct {
			Email struct{ Value json.RawMessage }
		}
	}
}

// facts are what a delivery says of one person, for an occurrence whose booking is read afterwards.
type facts struct {
	Email string    `json:"e,omitempty"`
	Phone string    `json:"p,omitempty"`
	At    time.Time `json:"t,omitzero"`
	By    string    `json:"by,omitempty"`
}

// reference names one person's occurrence. Its delivery id holds the delivery's time and the person's
// place in it, never who they are.
func reference(kind, uid string, sent time.Time, place int, said facts) (*v1.NotificationReference, error) {
	kept, err := json.Marshal(said)
	if err != nil {
		return nil, errResponse
	}
	return &v1.NotificationReference{
		Kind: kind, Id: uid, DeliveryId: "calcom-" + uid + "-" + kind + "-" + strconv.FormatInt(sent.UnixMilli(), 10) + "-" + strconv.Itoa(place),
		Facts: kept, Person: &v1.NotificationPerson{Email: said.Email, Phone: said.Phone},
	}, nil
}

// VerifyCallback reads one signed delivery. A booking's delivery holds the meeting; a no-show's names
// the booking and the person, so the meeting is read afterwards.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Cal.com signs no time, so a repeated delivery is known by its ids alone.
	if !signature.Verify(req, req.GetSettings()[secretSetting], time.Time{}) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var event delivery
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &event) != nil || event.Trigger == "" {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	sent := event.Payload
	var attendees []attendee
	for _, raw := range sent.Attendees {
		var one attendee
		if json.Unmarshal(raw, &one) != nil {
			return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		attendees = append(attendees, one)
	}
	var action string
	switch event.Trigger {
	case created, seatAcceptedTrigger:
		action = booked
	case rescheduledTrigger:
		action = rescheduled
	case cancelledTrigger:
		action = cancelled
	case noShowTrigger:
		return noShows(sent.BookingUID, event.Created, event.Payload.Attendees)
	default:
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	if !bookingUID.MatchString(sent.UID) || event.Created.IsZero() || (sent.SeatID != "" && !bookingUID.MatchString(sent.SeatID)) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	m := meeting{eventTypeID: sent.EventTypeID, eventTypeName: sent.EventTitle, start: sent.Start, end: sent.End}
	m.canceledBy = who(sent.CancelledBy, []string{sent.Organizer.Email}, attendees)
	// A request to reschedule does not say whether the booking is seated, so whose it is is read from it.
	if action == cancelled && sent.Request && len(attendees) > 1 {
		return read(requestKind, sent.UID, event.Created, m.canceledBy, attendees)
	}
	seated := sent.SeatID != "" || (sent.Seats != nil && *sent.Seats > 0)
	// The delivery of a seated booking a host confirms names no seat, which the booking does.
	if seated && action == booked && sent.SeatID == "" {
		return read(confirmedKind, sent.UID, event.Created, "", attendees)
	}
	// A host who merges two seated bookings sends the people of both, and nothing says who moved.
	if seated && action == rescheduled && sent.SeatID == "" && sent.From != sent.UID {
		return ignored("two seated bookings were merged, and the delivery does not say who moved"), nil
	}
	// A seat's delivery can list everyone in the slot, of whom the booker alone did something. The host's
	// cancellation or move of a seated booking is everyone's.
	people := attendees
	if !seated || (sent.SeatID != "" && len(attendees) > 1) {
		var email string
		_ = json.Unmarshal(sent.Responses.Email.Value, &email)
		people = booker(attendees, email)
	}
	// One id for a booking made, and one for each time a booking is moved without becoming another.
	id := bookingID(sent.UID)
	switch {
	case action == cancelled:
		id = "calcom-" + sent.UID + "-canceled"
	case action == rescheduled && sent.From == sent.UID:
		id = "calcom-" + sent.UID + "-moved-" + strconv.FormatInt(sent.Start.Unix(), 10)
	}
	var operations []*v1.EventSourceResult
	for place, person := range people {
		if !person.named() {
			continue
		}
		var seat string
		switch {
		case !seated:
		case sent.SeatID != "":
			seat = sent.SeatID
		default:
			// Nothing names the seat, so the delivery and the person's place in it do.
			seat = strconv.FormatInt(event.Created.UnixMilli(), 10) + "-" + strconv.Itoa(place)
		}
		items, err := m.operations(seatID(id, seat), action, person, event.Created)
		if err != nil {
			return nil, err
		}
		operations = append(operations, items...)
	}
	if len(operations) == 0 {
		return ignored("the booking names no invitee by email or phone"), nil
	}
	delivered := operations[0].GetMessageId()
	if len(operations) > 2 {
		delivered = id + "-" + strconv.FormatInt(event.Created.UnixMilli(), 10)
	}
	return verified(&v1.BusinessEvents{DeliveryId: delivered, Operations: operations}), nil
}

// read names an occurrence for each person listed, whose part in it the booking tells.
func read(kind, uid string, sent time.Time, by string, attendees []attendee) (*v1.VerifyCallbackResponse, error) {
	var references []*v1.NotificationReference
	for place, person := range attendees {
		if !person.named() || len(references) == integrations.MaxNotificationReferences {
			continue
		}
		ref, err := reference(kind, uid, sent, place, facts{Email: person.address(), Phone: person.Phone, At: sent, By: by})
		if err != nil {
			return nil, err
		}
		references = append(references, ref)
	}
	if len(references) == 0 {
		return ignored("the booking names no invitee by email or phone"), nil
	}
	return verified(&v1.BusinessEvents{NotificationReferences: references}), nil
}

// noShows names one occurrence for each attendee marked as absent.
func noShows(uid string, sent time.Time, attendees []json.RawMessage) (*v1.VerifyCallbackResponse, error) {
	if !bookingUID.MatchString(uid) || sent.IsZero() {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	var references []*v1.NotificationReference
	for place, raw := range attendees {
		var one struct {
			Email  string
			NoShow bool `json:"noShow"`
		}
		if json.Unmarshal(raw, &one) != nil {
			return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		person := attendee{Email: one.Email}
		if !one.NoShow || person.address() == "" || len(references) == integrations.MaxNotificationReferences {
			continue
		}
		ref, err := reference(noShowKind, uid, sent, place, facts{Email: one.Email})
		if err != nil {
			return nil, err
		}
		references = append(references, ref)
	}
	if len(references) == 0 {
		return ignored("no attendee with an email address was marked as a no-show"), nil
	}
	return verified(&v1.BusinessEvents{NotificationReferences: references}), nil
}

// booking is a booking as the API gives it. A seated one has a seat for each attendee.
type booking struct {
	UID              string
	Status           string
	Start            time.Time
	End              time.Time
	Created          time.Time `json:"createdAt"`
	Updated          time.Time `json:"updatedAt"`
	CancelledBy      string    `json:"cancelledByEmail"`
	RescheduledFrom  string    `json:"rescheduledFromUid"`
	RescheduledTo    string    `json:"rescheduledToUid"`
	EventType        struct{ ID int64 }
	Hosts            []struct{ UUID, Email string }
	Attendees        []seat
	BookingResponses struct {
		Email json.RawMessage
	} `json:"bookingFieldsResponses"`
}

type seat struct {
	attendee
	Absent bool
	// Confirmation is absent for a seat that needed none.
	Confirmation string    `json:"confirmationStatus"`
	Seat         string    `json:"seatUid"`
	Status       string    `json:"status"`
	Joined       time.Time `json:"createdAt"`
}

func (b booking) seated() bool {
	return slices.ContainsFunc(b.Attendees, func(s seat) bool { return s.Seat != "" })
}

func (b booking) meeting(names map[int64]string) meeting {
	var hosts []string
	for _, host := range b.Hosts {
		hosts = append(hosts, host.Email)
	}
	attendees := make([]attendee, len(b.Attendees))
	for i, s := range b.Attendees {
		attendees[i] = s.attendee
	}
	return meeting{
		eventTypeID: b.EventType.ID, eventTypeName: names[b.EventType.ID], start: b.Start, end: b.End,
		canceledBy: who(b.CancelledBy, hosts, attendees),
	}
}

// unconfirmed tells whether the host has not accepted the seat.
func (s seat) unconfirmed() bool {
	return strings.EqualFold(s.Confirmation, "pending") || strings.EqualFold(s.Confirmation, "rejected")
}

// invitees are those the events of the booking are about.
func (b booking) invitees() []seat {
	if b.seated() || len(b.Attendees) == 0 {
		return b.Attendees
	}
	var email string
	_ = json.Unmarshal(b.BookingResponses.Email, &email)
	i := max(0, slices.IndexFunc(b.Attendees, func(s seat) bool { return strings.EqualFold(s.Email, email) }))
	return b.Attendees[i : i+1]
}

// eventTypeNames reads the titles of the event types, which no booking holds. One the key cannot read,
// such as a deleted one, has no name.
func (a *Adapter) eventTypeNames(ctx context.Context, key string, ids []int64) (map[int64]string, v1.CheckIssue, error) {
	names := map[int64]string{}
	for _, id := range ids {
		if _, known := names[id]; known || id <= 0 {
			continue
		}
		var answer struct{ Data struct{ Title string } }
		status, err := a.call(ctx, key, eventTypeVersion, http.MethodGet, "/v2/event-types/"+strconv.FormatInt(id, 10), nil, &answer)
		if err != nil {
			return nil, 0, err
		}
		switch status {
		case http.StatusOK, http.StatusForbidden, http.StatusNotFound:
			names[id] = answer.Data.Title
		default:
			return nil, issueOf(status), nil
		}
	}
	return names, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// ResolveNotification reads the booking of an occurrence and keeps it only for an invitee of it: a
// no-show for one still marked absent, dated at the meeting's start whenever the host marked it, and a
// confirmation for a seat that is accepted.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	ref := req.GetReference()
	var said facts
	if !slices.Contains([]string{noShowKind, requestKind, confirmedKind}, ref.GetKind()) || !bookingUID.MatchString(ref.GetId()) ||
		json.Unmarshal(ref.GetFacts(), &said) != nil || (said.Email == "" && said.Phone == "") {
		return nil, errResponse
	}
	key := req.GetCredentials()[keySetting]
	if key == "" {
		return &v1.ResolveNotificationResponse{Issue: v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS}, nil
	}
	var answer struct{ Data booking }
	status, err := a.call(ctx, key, bookingVersion, http.MethodGet, "/v2/bookings/"+ref.GetId(), nil, &answer)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		return gone(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	case http.StatusForbidden:
		return gone(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	default:
		return &v1.ResolveNotificationResponse{Issue: issueOf(status)}, nil
	}
	found := answer.Data
	if found.Start.IsZero() {
		return nil, errResponse
	}
	invitees := found.invitees()
	i := slices.IndexFunc(invitees, func(s seat) bool {
		if said.Email != "" {
			return strings.EqualFold(s.Email, said.Email)
		}
		return s.Phone == said.Phone
	})
	if i < 0 {
		return skipped("the attendee is not an invitee of the booking"), nil
	}
	person := invitees[i]
	action, id, at := cancelled, "calcom-"+ref.GetId()+"-canceled", said.At
	switch ref.GetKind() {
	case noShowKind:
		if !person.Absent {
			return skipped("the attendee is no longer marked absent"), nil
		}
		action, id, at = missed, "calcom-"+ref.GetId()+"-noshow", found.Start
	case confirmedKind:
		if person.unconfirmed() {
			return skipped("the host has not accepted the attendee's seat"), nil
		}
		action, id = booked, bookingID(ref.GetId())
		if found.RescheduledFrom != "" {
			action = rescheduled
		}
	}
	if at.IsZero() {
		return nil, errResponse
	}
	names, issue, err := a.eventTypeNames(ctx, key, []int64{found.EventType.ID})
	if err != nil {
		return nil, err
	}
	if issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, nil
	}
	m := found.meeting(names)
	if action == cancelled {
		m.canceledBy = said.By
	}
	items, err := m.operations(seatID(id, person.Seat), action, person.attendee, at)
	if err != nil {
		return nil, err
	}
	return resolved(items...), nil
}

func resolved(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{
		Operations: &v1.NotificationOperations{Items: items},
	}}
}

func skipped(reason string) *v1.ResolveNotificationResponse {
	return resolved(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

func gone(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

// ReadImportPage reads one page of every booking the key lists, and keeps those the account's user
// hosts: the list also holds the meetings they attend. A booking never accepted is left out.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	refuse := func(issue v1.CheckIssue) (*v1.ReadImportPageResponse, error) {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	key := req.GetCredentials()[keySetting]
	if key == "" {
		return refuse(v1.CheckIssue_CHECK_ISSUE_INVALID_CREDENTIALS)
	}
	var end time.Time
	if bound := req.GetWindow().GetOccurredBefore(); bound != "" {
		parsed, err := time.Parse(time.RFC3339, bound)
		if err != nil {
			return nil, errResponse
		}
		end = parsed
	}
	user, issue, err := a.me(ctx, key)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	query := url.Values{"limit": {strconv.Itoa(pageSize)}}
	if cursor := string(req.GetCheckpoint()); cursor != "" {
		query.Set("cursor", cursor)
	}
	var page struct {
		Data       []booking
		Pagination struct {
			Next string `json:"nextCursor"`
			More bool   `json:"hasMore"`
		}
	}
	status, err := a.call(ctx, key, listVersion, http.MethodGet, "/v2/bookings?"+query.Encode(), nil, &page)
	if err != nil || issueOf(status) != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issueOf(status)}, err
	}
	var hosted []booking
	var ids []int64
	for _, b := range page.Data {
		for _, host := range b.Hosts {
			if host.UUID == user.UUID {
				hosted, ids = append(hosted, b), append(ids, b.EventType.ID)
				break
			}
		}
	}
	names, issue, err := a.eventTypeNames(ctx, key, ids)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	reply := &v1.ReadImportPageResponse{}
	for _, b := range hosted {
		if err := add(reply, b, b.meeting(names), end); err != nil {
			return nil, err
		}
	}
	if !page.Pagination.More {
		reply.Complete = true
		return reply, nil
	}
	if page.Pagination.Next == "" || page.Pagination.Next == string(req.GetCheckpoint()) {
		return nil, errResponse
	}
	reply.Checkpoint = []byte(page.Pagination.Next)
	return reply, nil
}

func unreadable(id string) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
		Skipped: &v1.SkippedRecord{ExternalId: id, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID},
	}}
}

// add puts into the page what happened to the booking's invitees before end. Cal.com tells no time of a
// cancellation, so none is imported.
func add(reply *v1.ReadImportPageResponse, b booking, m meeting, end time.Time) error {
	status := strings.ToLower(b.Status)
	// A seated booking that everyone left holds nobody.
	if (status != "accepted" && status != "cancelled") || (status == "cancelled" && len(b.Attendees) == 0) {
		return nil
	}
	if !bookingUID.MatchString(b.UID) || b.Created.IsZero() || len(b.Attendees) == 0 {
		reply.Operations = append(reply.Operations, unreadable(b.UID))
		return nil
	}
	for _, person := range b.invitees() {
		if person.unconfirmed() {
			continue
		}
		if !person.named() || (person.Seat != "" && !bookingUID.MatchString(person.Seat)) {
			reply.Operations = append(reply.Operations, unreadable(b.UID))
			continue
		}
		type happened struct {
			id, action string
			at         time.Time
		}
		made := happened{bookingID(b.UID), booked, b.Created}
		if !person.Joined.IsZero() {
			made.at = person.Joined
		}
		if b.RescheduledFrom != "" {
			made.action = rescheduled
		}
		all := []happened{made}
		left := status == "cancelled" || strings.EqualFold(person.Status, "cancelled")
		if person.Absent && !left && !b.Start.IsZero() {
			all = append(all, happened{"calcom-" + b.UID + "-noshow", missed, b.Start})
		}
		for _, one := range all {
			if !end.IsZero() && !one.at.Before(end) {
				continue
			}
			track, err := m.track(seatID(one.id, person.Seat), one.action, person.attendee, one.at)
			if err != nil {
				return err
			}
			reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: track}})
		}
	}
	return nil
}
