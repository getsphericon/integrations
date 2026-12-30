package getcourse

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

const (
	pageSize  = 500
	pageBytes = 3 << 19
	// An export with more rows is asked for again in halves of its dates, since each page of it is
	// one more request that returns all of it.
	maxRows = 5000
	// Older than the service itself, so that the first export reaches every record.
	firstDate = "2010-01-01"
	// An export just started is not ready, and asking would spend a request of the limit.
	buildTime = 20 * time.Second
	// An export neither ready nor readable for this long is asked for again.
	exportLifetime = 2 * time.Hour
	// Past this age most calls leave an export alone, so that a slow one does not spend the limit.
	slowAfter = 5 * time.Minute
	slowLooks = 4
)

// span is a period of dates an export is filtered by, both ends included.
type span [2]string

// position is the checkpoint: the periods left to read, the last one first; the export of that one,
// when it was asked for, and how many of its rows were returned.
type position struct {
	Spans   []span `json:"w"`
	Export  int64  `json:"e,omitempty"`
	Started int64  `json:"s,omitempty"`
	Offset  int    `json:"o,omitempty"`
}

// read is what one call reads: the export to ask for, the date it is filtered by, its first and last
// date and what a row of it becomes.
type read struct {
	export, filter string
	first, last    string
	record         func(table, []any) (*v1.ImportOperation, error)
}

func readOf(req *v1.ReadImportPageRequest) (read, bool) {
	window := req.GetWindow()
	changes := window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != ""
	switch req.GetStreamId() {
	case usersStream:
		// A day past today, since GetCourse does not say in which time zone it reads a date.
		last := time.Now().UTC().AddDate(0, 0, 1).Format(time.DateOnly)
		return read{export: "users", filter: "created_at", first: firstDate, last: last, record: customer}, !changes
	case ordersStream:
		return ordersRead(window)
	}
	return read{}, false
}

func (p position) valid() bool {
	if len(p.Spans) == 0 || p.Export < 0 || p.Offset < 0 {
		return false
	}
	for _, s := range p.Spans {
		for _, date := range s {
			if _, err := time.Parse(time.DateOnly, date); err != nil {
				return false
			}
		}
	}
	return true
}

// split halves the period being read, the earlier half to be read first. The halves share a day, as
// GetCourse does not say whether the end of a period is in it.
func (p position) split() (position, bool) {
	current := p.Spans[len(p.Spans)-1]
	from, err := time.Parse(time.DateOnly, current[0])
	to, toErr := time.Parse(time.DateOnly, current[1])
	days := int(to.Sub(from) / (24 * time.Hour))
	if err != nil || toErr != nil || days < 2 {
		return p, false
	}
	middle := from.AddDate(0, 0, days/2).Format(time.DateOnly)
	spans := append(p.Spans[:len(p.Spans)-1:len(p.Spans)-1], span{middle, current[1]}, span{current[0], middle})
	return position{Spans: spans}, true
}

// next goes on to another page: of the same export, or of the periods that are left.
func next(p position, out *v1.ReadImportPageResponse) (*v1.ReadImportPageResponse, error) {
	if len(p.Spans) == 0 {
		out.Complete = true
		return out, nil
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, errResponse
	}
	out.Checkpoint = raw
	return out, nil
}

func (p position) done() position { return position{Spans: p.Spans[:len(p.Spans)-1]} }

func refused(issue *v1.Issue) *v1.ReadImportPageResponse {
	return &v1.ReadImportPageResponse{Issue: issue}
}

// ReadImportPage moves an export of the account one step: asks for it, or returns a page of its rows.
// An export that is not ready is THROTTLED, so that the caller comes back later with the same
// checkpoint.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	what, ok := readOf(req)
	if !ok {
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}), nil
	}
	to, issue := accountOf(req.GetAccount().GetCredentials().GetValues())
	if issue != nil {
		return refused(issue), nil
	}
	if req.GetAccount().GetId() != to.name {
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}), nil
	}
	at := position{Spans: []span{{what.first, what.last}}}
	if len(req.GetCheckpoint()) != 0 {
		at = position{}
		if json.Unmarshal(req.GetCheckpoint(), &at) != nil || !at.valid() {
			return nil, errResponse
		}
	}
	if at.Export == 0 {
		return a.start(ctx, to, what, at)
	}
	return a.collect(ctx, to, what, at)
}

func (a *Adapter) start(ctx context.Context, to account, what read, at position) (*v1.ReadImportPageResponse, error) {
	current := at.Spans[len(at.Spans)-1]
	reply, got, err := a.call(ctx, to, http.MethodGet, what.export, url.Values{
		what.filter + "[from]": {current[0]}, what.filter + "[to]": {current[1]},
	})
	switch {
	case err != nil:
		return nil, err
	case reply.empty():
		return next(at.done(), &v1.ReadImportPageResponse{})
	case got.Issue != nil:
		return refused(got.Issue), nil
	}
	var info struct {
		ID json.Number `json:"export_id"`
	}
	if json.Unmarshal(reply.Info, &info) != nil {
		return nil, errResponse
	}
	if at.Export, err = info.ID.Int64(); err != nil || at.Export <= 0 {
		return nil, errResponse
	}
	at.Started, at.Offset = time.Now().Unix(), 0
	return next(at, &v1.ReadImportPageResponse{})
}

func (a *Adapter) collect(ctx context.Context, to account, what read, at position) (*v1.ReadImportPageResponse, error) {
	age := time.Since(time.Unix(at.Started, 0))
	// The export of a page already returned is ready, so only its first is waited for.
	if at.Offset == 0 && (age < buildTime || age > slowAfter && !a.look()) {
		return refused(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED}), nil
	}
	restart := func() (*v1.ReadImportPageResponse, error) {
		at.Export, at.Started, at.Offset = 0, 0, 0
		return next(at, &v1.ReadImportPageResponse{})
	}
	// halve asks for the period again in two, and refuses one that cannot be halved.
	halve := func(refusal *v1.Issue) (*v1.ReadImportPageResponse, error) {
		if halves, ok := at.split(); ok {
			return next(halves, &v1.ReadImportPageResponse{})
		}
		return refused(refusal), nil
	}
	download, cancel := context.WithTimeout(ctx, a.download)
	defer cancel()
	reply, got, err := a.call(download, to, http.MethodGet, "exports/"+strconv.FormatInt(at.Export, 10), nil)
	issue := got.Issue
	switch {
	// The download's own time ran out, not the caller's.
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		return halve(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE})
	case err != nil:
		return nil, err
	// A successful answer is refused only when it is too large to read.
	case got.Status/100 == 2 && issue.GetKind() == v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED:
		return halve(&v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED})
	case reply.empty():
		return next(at.done(), &v1.ReadImportPageResponse{})
	}
	if issue != nil {
		// A refusal of the key or of the limit says nothing of the export.
		switch {
		case age <= exportLifetime:
		// An export not built in all this time may be too large to build.
		case reply.code() == codeNotReady:
			if halves, ok := at.split(); ok {
				return next(halves, &v1.ReadImportPageResponse{})
			}
			return restart()
		// It can be gone by now.
		case issue.GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || issue.GetKind() == v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED ||
			issue.GetKind() == v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED:
			return restart()
		}
		return refused(issue), nil
	}
	table, err := tableOf(reply.Info)
	if err != nil {
		return nil, err
	}
	if len(table.rows) > maxRows && at.Offset == 0 {
		if halves, ok := at.split(); ok {
			return next(halves, &v1.ReadImportPageResponse{})
		}
	}
	out := &v1.ReadImportPageResponse{}
	size, index := 0, min(at.Offset, len(table.rows))
	for ; index < len(table.rows) && len(out.Operations) < pageSize && size < pageBytes; index++ {
		operation, err := what.record(table, table.rows[index])
		if err != nil {
			return nil, err
		}
		if operation != nil {
			out.Operations = append(out.Operations, operation)
			size += proto.Size(operation)
		}
	}
	if index < len(table.rows) {
		at.Offset = index
		return next(at, out)
	}
	return next(at.done(), out)
}
