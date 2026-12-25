package acuity

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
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

	// pageSize is the list's default max, the only length Acuity documents. A read of that many appointments
	// may have been cut off; its two operations each are well within the contract's 500.
	pageSize = 100
)

var errBusyDay = errors.New("one day of one Acuity Scheduling calendar and appointment type holds more appointments than a read returns")

// appointment is one person's appointment; each seat of a class is one too. The intake forms and the
// notes are never read. Acuity keeps no time of a rescheduling or a cancellation.
type appointment struct {
	ID        int64
	Email     string
	FirstName string
	LastName  string
	// Type is the appointment type's name.
	Type       string
	TypeID     int64 `json:"appointmentTypeID"`
	CalendarID int64 `json:"calendarID"`
	// Datetime and Created carry their own UTC offset. Acuity's reference names only DateCreated, a day
	// written out in English.
	Datetime    string
	Created     string `json:"datetimeCreated"`
	DateCreated string `json:"dateCreated"`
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

// made is when the appointment was booked: the moment, or else the start in UTC of the day.
func (p appointment) made() time.Time {
	if at := moment(p.Created); !at.IsZero() {
		return at
	}
	at, err := time.Parse("January 2, 2006", p.DateCreated)
	if err != nil {
		return time.Time{}
	}
	return at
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

// position is where an import stands. The list has no cursor, only days to read between and a length, so
// it is read from a day on, and Read holds what the last read returned of that day and later. A day that
// fills a read by itself is read again by calendar, and a full calendar by appointment type.
type position struct {
	Day  string           `json:"d"`
	Read map[int64]string `json:"r,omitempty"` // The day of each.
	// Split says Day is read by calendar. Calendar is the last one read whole, and Type the last
	// appointment type read of the one after it.
	Split    bool  `json:"s,omitempty"`
	Calendar int64 `json:"c,omitempty"`
	Type     int64 `json:"t,omitempty"`
}

// importer is one page of an import.
type importer struct {
	a     *Adapter
	c     credentials
	end   time.Time
	reply *v1.ReadImportPageResponse
}

// get reads one of Acuity's lists, and notes on the page why it could not.
func (i *importer) get(ctx context.Context, path string, output any) (bool, error) {
	status, err := i.a.call(ctx, i.c, http.MethodGet, path, nil, output)
	if err != nil {
		return false, err
	}
	i.reply.Issue = issueOf(status)
	return i.reply.Issue == v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// appointments reads the first ones that match, in the order they start, canceled ones too.
func (i *importer) appointments(ctx context.Context, query url.Values) ([]appointment, bool, error) {
	query.Set("showall", "true")
	query.Set("excludeForms", "true")
	query.Set("direction", "ASC")
	query.Set("max", strconv.Itoa(pageSize))
	var list []appointment
	ok, err := i.get(ctx, "/appointments?"+query.Encode(), &list)
	return list[:min(len(list), pageSize)], ok, err
}

// ids are those of the account's calendars or appointment types, ascending.
func (i *importer) ids(ctx context.Context, path string) ([]int64, bool, error) {
	var list []struct{ ID int64 }
	ok, err := i.get(ctx, path, &list)
	ids := make([]int64, 0, len(list))
	for _, one := range list {
		ids = append(ids, one.ID)
	}
	slices.Sort(ids)
	return ids, ok, err
}

func after(ids []int64, last int64) (int64, bool) {
	at, found := slices.BinarySearch(ids, last)
	if found {
		at++
	}
	if at >= len(ids) {
		return 0, false
	}
	return ids[at], true
}

// ReadImportPage reads the appointments in the order they start.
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
	i := &importer{a: a, c: c, end: end, reply: &v1.ReadImportPageResponse{}}
	if at.Split {
		at, err = i.split(ctx, at)
	} else {
		at, err = i.from(ctx, at)
	}
	if err != nil {
		return nil, err
	}
	if i.reply.Issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ReadImportPageResponse{Issue: i.reply.Issue}, nil
	}
	if !i.reply.Complete {
		if i.reply.Checkpoint, err = json.Marshal(at); err != nil {
			return nil, errResponse
		}
	}
	return i.reply, nil
}

// from reads on from a day. Only a read that brings nothing new ends the import, never a short one.
func (i *importer) from(ctx context.Context, at position) (position, error) {
	list, ok, err := i.appointments(ctx, url.Values{"minDate": {at.Day}})
	if !ok || err != nil {
		return at, err
	}
	days := map[int64]string{}
	last, added := at.Day, false
	for _, one := range list {
		day, _, _ := strings.Cut(one.Datetime, "T")
		days[one.ID], last = max(day, at.Day), max(day, last)
		if _, read := at.Read[one.ID]; !read {
			added = true
			if err := add(i.reply, one, i.end); err != nil {
				return at, err
			}
		}
	}
	next := position{Day: last, Read: map[int64]string{}}
	switch {
	case added:
		// The day before the last one read is kept, as Acuity does not say in which time zone it
		// compares the days.
		if day, err := time.Parse(time.DateOnly, last); err == nil {
			next.Day = max(at.Day, day.AddDate(0, 0, -1).Format(time.DateOnly))
		}
	case at.Day < last:
	case len(list) < pageSize:
		i.reply.Complete = true
	default:
		return position{Day: at.Day, Split: true}, nil
	}
	for id, day := range days {
		if day >= next.Day {
			next.Read[id] = day
		}
	}
	return next, nil
}

// split reads one more calendar, or one more appointment type of a calendar, of a day too full to be read
// whole. An appointment read before is given again under the same message id.
func (i *importer) split(ctx context.Context, at position) (position, error) {
	calendars, ok, err := i.ids(ctx, "/calendars")
	if !ok || err != nil {
		return at, err
	}
	if len(calendars) == 0 {
		return at, errBusyDay
	}
	calendar, left := after(calendars, at.Calendar)
	if !left {
		day, err := time.Parse(time.DateOnly, at.Day)
		if err != nil {
			return at, errResponse
		}
		return position{Day: day.AddDate(0, 0, 1).Format(time.DateOnly)}, nil
	}
	query := url.Values{"minDate": {at.Day}, "maxDate": {at.Day}, "calendarID": {strconv.FormatInt(calendar, 10)}}
	if at.Type == 0 {
		list, ok, err := i.appointments(ctx, query)
		if !ok || err != nil {
			return at, err
		}
		if len(list) < pageSize {
			at.Calendar = calendar
			return at, i.addAll(list)
		}
	}
	types, ok, err := i.ids(ctx, "/appointment-types")
	if !ok || err != nil {
		return at, err
	}
	kind, left := after(types, at.Type)
	if !left {
		return at, errBusyDay
	}
	query.Set("appointmentTypeID", strconv.FormatInt(kind, 10))
	list, ok, err := i.appointments(ctx, query)
	if !ok || err != nil {
		return at, err
	}
	if len(list) == pageSize {
		return at, errBusyDay
	}
	if _, more := after(types, kind); more {
		at.Type = kind
	} else {
		at.Calendar, at.Type = calendar, 0
	}
	return at, i.addAll(list)
}

func (i *importer) addAll(list []appointment) error {
	for _, one := range list {
		if err := add(i.reply, one, i.end); err != nil {
			return err
		}
	}
	return nil
}

// add puts into the page what the appointment says happened before end: that it was booked, and that the
// person did not come. A rescheduling leaves no trace and a cancellation has no time.
func add(reply *v1.ReadImportPageResponse, one appointment, end time.Time) error {
	made, start := one.made(), moment(one.Datetime)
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
