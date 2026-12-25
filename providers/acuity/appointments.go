package acuity

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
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

	// An appointment makes at most two operations, well within the contract's 500.
	pageSize = 200
	// maxCheckpoint is the contract's bound.
	maxCheckpoint = 8192
)

// appointment is one person's appointment; each seat of a class is one too. The intake forms and the
// notes are never read. Acuity keeps no time of a rescheduling or a cancellation.
type appointment struct {
	ID        int64
	Email     string
	FirstName string
	LastName  string
	// Type is the appointment type's name.
	Type   string
	TypeID int64 `json:"appointmentTypeID"`
	// Datetime and Created carry their own UTC offset.
	Datetime string
	Created  string `json:"datetimeCreated"`
	// Duration is in minutes, written as a string.
	Duration json.RawMessage
	NoShow   bool `json:"noShow"`
}

// moment reads a time as Acuity writes it, with an offset without a colon, and gives the zero time for
// anything else.
func moment(value string) time.Time {
	for _, layout := range []string{"2006-01-02T15:04:05-0700", time.RFC3339} {
		if at, err := time.Parse(layout, value); err == nil {
			return at
		}
	}
	return time.Time{}
}

func (p appointment) id() string { return "acuity-" + strconv.FormatInt(p.ID, 10) }

func (p appointment) track(id, action string, at time.Time) (*v1.EventSourceResult, error) {
	properties := map[string]string{}
	if p.TypeID > 0 {
		properties["eventTypeId"] = strconv.FormatInt(p.TypeID, 10)
	}
	if p.Type != "" {
		properties["eventTypeName"] = p.Type
	}
	if start := moment(p.Datetime); !start.IsZero() {
		properties["startTime"] = start.UTC().Format(time.RFC3339)
		if minutes, err := strconv.Atoi(strings.Trim(string(p.Duration), `"`)); err == nil && minutes > 0 {
			properties["endTime"] = start.Add(time.Duration(minutes) * time.Minute).UTC().Format(time.RFC3339)
		}
	}
	recorded, err := json.Marshal(properties)
	if err != nil {
		return nil, errResponse
	}
	return &v1.EventSourceResult{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: timestamppb.New(at), Email: p.Email,
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
	}, nil
}

// operations are the claim of who the person is and what happened.
func (p appointment) operations(id, action string, at time.Time) ([]*v1.EventSourceResult, error) {
	traits := map[string]string{"email": p.Email}
	for name, value := range map[string]string{"firstName": p.FirstName, "lastName": p.LastName} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	track, trackErr := p.track(id, action, at)
	if cmp.Or(claimErr, trackErr) != nil {
		return nil, errResponse
	}
	return []*v1.EventSourceResult{{
		Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: track.OccurredAt, Email: p.Email,
		Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
	}, track}, nil
}

// position is where an import stands: the day the next read starts at, and the appointments of that day
// and later that were read already. The list has no cursor, only a day to start at and a length.
type position struct {
	Day  string           `json:"d"`
	Read map[int64]string `json:"r,omitempty"` // The day of each.
}

// next keeps the day before the last one read, as Acuity does not say in which time zone it compares
// the days.
func next(read map[int64]string, last string) (position, []byte, error) {
	from := last
	if day, err := time.Parse(time.DateOnly, last); err == nil {
		from = day.AddDate(0, 0, -1).Format(time.DateOnly)
	}
	for {
		at := position{Day: from, Read: map[int64]string{}}
		for id, day := range read {
			if day >= from {
				at.Read[id] = day
			}
		}
		encoded, err := json.Marshal(at)
		if err != nil {
			return at, nil, errResponse
		}
		if len(encoded) <= maxCheckpoint {
			return at, encoded, nil
		}
		// A very busy day fills the checkpoint: keep that day alone.
		if from == last {
			return at, nil, errResponse
		}
		from = last
	}
}

// ReadImportPage reads the appointments in the order they start, canceled ones too.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	at := position{Day: "1970-01-01"}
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
	c, issue, err := a.bound(ctx, req.GetCredentials(), req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	length := len(at.Read) + pageSize
	query := url.Values{
		"showall": {"true"}, "excludeForms": {"true"}, "direction": {"ASC"}, "minDate": {at.Day}, "max": {strconv.Itoa(length)},
	}
	var list []appointment
	status, err := a.call(ctx, c, http.MethodGet, "/appointments?"+query.Encode(), nil, &list)
	if err != nil || issueOf(status) != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: issueOf(status)}, err
	}
	reply := &v1.ReadImportPageResponse{}
	read := at.Read
	if read == nil {
		read = map[int64]string{}
	}
	added, left, last := 0, false, at.Day
	for _, one := range list {
		if _, ok := read[one.ID]; ok {
			continue
		}
		if added == pageSize {
			left = true
			break
		}
		added++
		day, _, _ := strings.Cut(one.Datetime, "T")
		read[one.ID], last = day, max(day, last)
		if err := add(reply, one, end); err != nil {
			return nil, err
		}
	}
	if !left && len(list) < length {
		reply.Complete = true
		return reply, nil
	}
	if added == 0 {
		return nil, errResponse
	}
	if _, reply.Checkpoint, err = next(read, last); err != nil {
		return nil, err
	}
	return reply, nil
}

// add puts into the page what the appointment says happened before end: that it was booked, and that the
// person did not come. A rescheduling leaves no trace and a cancellation has no time.
func add(reply *v1.ReadImportPageResponse, one appointment, end time.Time) error {
	made, start := moment(one.Created), moment(one.Datetime)
	if one.ID <= 0 || one.Email == "" || made.IsZero() {
		id := ""
		if one.ID > 0 {
			id = strconv.FormatInt(one.ID, 10)
		}
		reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{
			Skipped: &v1.SkippedRecord{ExternalId: id, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID},
		}})
		return nil
	}
	put := func(id, action string, at time.Time) error {
		if at.IsZero() || (!end.IsZero() && !at.Before(end)) {
			return nil
		}
		track, err := one.track(id, action, at)
		if err != nil {
			return err
		}
		reply.Operations = append(reply.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Event{Event: track}})
		return nil
	}
	if err := put(one.id()+"-booked", booked, made); err != nil || !one.NoShow {
		return err
	}
	return put(one.id()+"-noshow", missed, start)
}
