package calendly

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	booked      = "Meeting Booked"
	rescheduled = "Meeting Rescheduled"
	cancelled   = "Meeting Canceled"
	missed      = "Meeting No-Show"

	eventsPerPage = "10"
	// fullPage stops a page before the next invitees could take it past the contract's 500 operations.
	fullPage = 200
)

// invitee is one person's booking of a meeting. The answers to the booking questions and the
// cancellation's reason are never read.
type invitee struct {
	URI         string
	Email       string
	Name        string
	First       string    `json:"first_name"`
	Last        string    `json:"last_name"`
	Created     time.Time `json:"created_at"`
	Rescheduled bool
	Old         string `json:"old_invitee"`
	NoShow      *struct {
		URI     string
		Created time.Time `json:"created_at"`
	} `json:"no_show"`
	Cancellation *struct {
		By      string    `json:"canceler_type"`
		Created time.Time `json:"created_at"`
	}
}

type meeting struct {
	URI string
	// Name is the event type's.
	Name      string
	EventType string    `json:"event_type"`
	Start     time.Time `json:"start_time"`
	End       time.Time `json:"end_time"`
}

// occurrence is one thing a booking's invitee did or had happen, with the same id whether a webhook or
// the import reports it.
type occurrence struct {
	action, id, canceledBy string
	at                     time.Time
}

// booking is the making of the invitee's booking, which replaces an earlier one when rescheduled.
func (i invitee) booking() (occurrence, bool) {
	o := occurrence{action: booked, id: "calendly-" + last(i.URI) + "-booked", at: i.Created}
	if i.Old != "" {
		o.action, o.id = rescheduled, "calendly-"+last(i.URI)+"-rescheduled"
	}
	return o, !i.Created.IsZero()
}

func (i invitee) cancellation() (occurrence, bool) {
	if i.Cancellation == nil || i.Cancellation.Created.IsZero() {
		return occurrence{}, false
	}
	o := occurrence{action: cancelled, id: "calendly-" + last(i.URI) + "-canceled", at: i.Cancellation.Created}
	if by := i.Cancellation.By; by == "host" || by == "invitee" {
		o.canceledBy = by
	}
	return o, true
}

// missed is the host's mark that the invitee did not come. A mark taken back and made again is another.
func (i invitee) missed() (occurrence, bool) {
	if i.NoShow == nil || last(i.NoShow.URI) == "" || i.NoShow.Created.IsZero() {
		return occurrence{}, false
	}
	return occurrence{action: missed, id: "calendly-" + last(i.URI) + "-noshow-" + last(i.NoShow.URI), at: i.NoShow.Created}, true
}

func (o occurrence) track(i invitee, m meeting) (*v1.EventSourceResult, error) {
	properties := map[string]string{}
	for name, value := range map[string]string{
		"eventTypeId": last(m.EventType), "eventTypeName": m.Name, "canceledBy": o.canceledBy,
	} {
		if value != "" {
			properties[name] = value
		}
	}
	for name, value := range map[string]time.Time{"startTime": m.Start, "endTime": m.End} {
		if !value.IsZero() {
			properties[name] = value.UTC().Format(time.RFC3339)
		}
	}
	recorded, err := json.Marshal(properties)
	if err != nil {
		return nil, errResponse
	}
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: o.id, OccurredAt: timestamppb.New(o.at), Email: i.Email,
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: o.action, PropertiesJson: recorded}},
	}, nil
}

// operations are the claim of who the invitee is and what happened.
func (o occurrence) operations(i invitee, m meeting) (identify, track *v1.EventSourceResult, err error) {
	first, family := i.First, i.Last
	if first == "" && family == "" {
		first, family, _ = strings.Cut(strings.TrimSpace(i.Name), " ")
	}
	traits := map[string]string{"email": i.Email}
	for name, value := range map[string]string{"firstName": first, "lastName": strings.TrimSpace(family)} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	track, trackErr := o.track(i, m)
	if cmp.Or(claimErr, trackErr) != nil {
		return nil, nil, errResponse
	}
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: track.MessageId, OccurredAt: track.OccurredAt, Email: i.Email,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
	}, track, nil
}

// history is what the invitee's record says happened, as the webhooks would have reported it.
func (i invitee) history() []occurrence {
	var all []occurrence
	if o, ok := i.booking(); ok {
		all = append(all, o)
	}
	// The cancellation of a rescheduled booking is the new booking's rescheduling.
	if o, ok := i.cancellation(); ok && !i.Rescheduled {
		all = append(all, o)
	}
	if o, ok := i.missed(); ok {
		all = append(all, o)
	}
	return all
}

// position is where an import stands: the page of meetings, and when a meeting's invitees did not fit
// in one answer, that meeting and the page of its invitees.
type position struct {
	Page     string `json:"p,omitempty"`
	Meeting  string `json:"m,omitempty"`
	Invitees string `json:"i,omitempty"`
}

// ReadImportPage reads the meetings in the order they start, and each meeting's invitees.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	refuse := func(issue *v1.Issue) (*v1.ReadImportPageResponse, error) {
		return &v1.ReadImportPageResponse{Issue: issue}, nil
	}
	token := req.GetAccount().GetCredentials().GetValues()[tokenSetting]
	if token == "" {
		return refuse(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	var at position
	if len(req.GetCheckpoint()) != 0 && json.Unmarshal(req.GetCheckpoint(), &at) != nil {
		return nil, errResponse
	}
	var end time.Time
	if bound := req.GetWindow().GetOccurredBefore(); bound != "" {
		parsed, err := time.Parse(time.RFC3339, bound)
		if err != nil {
			return nil, errResponse
		}
		end = parsed
	}
	o, issue, err := a.owner(ctx, token, req.GetAccount().GetId())
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	// The token may belong to another account than the one the meetings are kept under.
	if o.accountID() != req.GetAccount().GetId() {
		return refuse(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS})
	}
	if o.refused() {
		return refuse(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED})
	}
	query := o.filter()
	query.Set("count", eventsPerPage)
	query.Set("sort", "start_time:asc")
	if at.Page != "" {
		query.Set("page_token", at.Page)
	}
	var page struct {
		Collection []meeting `exchange:"required"`
		Pagination pagination
	}
	got, err := a.call(ctx, token, http.MethodGet, "/scheduled_events?"+query.Encode(), nil, &page)
	if err != nil || got.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: got.Issue}, err
	}
	// A meeting that left the page since the last call makes the page be read again, whose ids are the same.
	start := max(0, slices.IndexFunc(page.Collection, func(m meeting) bool { return last(m.URI) == at.Meeting }))
	invitees := ""
	if start < len(page.Collection) && last(page.Collection[start].URI) == at.Meeting {
		invitees = at.Invitees
	}
	reply := &v1.ReadImportPageResponse{}
	checkpoint := func(next position) (*v1.ReadImportPageResponse, error) {
		if reply.Checkpoint, err = json.Marshal(next); err != nil {
			return nil, errResponse
		}
		return reply, nil
	}
	for _, m := range page.Collection[start:] {
		id := last(m.URI)
		if id == "" {
			return nil, errResponse
		}
		for {
			if len(reply.Operations) >= fullPage {
				return checkpoint(position{Page: at.Page, Meeting: id, Invitees: invitees})
			}
			list := url.Values{"count": {"100"}}
			if invitees != "" {
				list.Set("page_token", invitees)
			}
			var people struct {
				Collection []invitee `exchange:"required"`
				Pagination pagination
			}
			got, err := a.call(ctx, token, http.MethodGet, "/scheduled_events/"+id+"/invitees?"+list.Encode(), nil, &people)
			if err != nil {
				return nil, err
			}
			// A meeting whose data was deleted since it was listed has no invitees to read.
			if got.Status == http.StatusNotFound {
				break
			}
			if got.Issue != nil {
				return refuse(got.Issue)
			}
			for _, person := range people.Collection {
				if err := add(reply, person, m, end); err != nil {
					return nil, err
				}
			}
			if invitees, err = people.Pagination.token(invitees); err != nil {
				return nil, err
			}
			if invitees == "" {
				break
			}
		}
		invitees = ""
	}
	next, err := page.Pagination.token(at.Page)
	if err != nil {
		return nil, err
	}
	if next == "" {
		reply.Complete = true
		return reply, nil
	}
	return checkpoint(position{Page: next})
}

// add puts into the page what happened to the invitee before end.
func add(reply *v1.ReadImportPageResponse, person invitee, m meeting, end time.Time) error {
	id := last(person.URI)
	history := person.history()
	if id == "" || person.Email == "" || len(history) == 0 {
		reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
			Skipped: &v1.SkippedRecord{ExternalId: id, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID},
		}})
		return nil
	}
	for _, o := range history {
		if !end.IsZero() && !o.at.Before(end) {
			continue
		}
		track, err := o.track(person, m)
		if err != nil {
			return err
		}
		reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: track}})
	}
	return nil
}
