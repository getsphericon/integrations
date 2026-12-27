// Package exchange carries one HTTP request to a Provider's service and reads the answer the same way
// for every adapter: which refusal lasts and which passes, what is too large to read, and whether a
// message may have been taken. An adapter builds its requests with Resty and keeps only what is its
// service's own.
package exchange

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"reflect"
	"sync/atomic"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"resty.dev/v3"
)

const defaultLimit = 16 << 20

// errRequest is a request that could not be made. It leaves out why: the reason can quote the address,
// and with it a key.
var errRequest = errors.New("cannot make the provider request")

// Service is one Provider's service. It is safe for concurrent use.
type Service struct {
	client    *resty.Client
	limit     int64
	entered   bool
	noContent bool
	explain   func(Answer) *v1.Issue
}

// Option is what a service has of its own.
type Option func(*Service)

// Limit replaces the 16 MiB read of an answer at most. Write the reason beside it.
func Limit(size int64) Option {
	return func(s *Service) { s.limit = size }
}

// EnteredAddress says that the Member enters the service's address, so a redirect means it is not the
// one the service answers at.
func EnteredAddress() Option {
	return func(s *Service) { s.entered = true }
}

// NoContent says that the service answers 204 when there is nothing to list, which leaves output as it
// is. For any other service a 204 in place of what was asked for is no usable answer.
func NoContent() Option {
	return func(s *Service) { s.noContent = true }
}

// Explain reads what a status alone does not tell, such as an error code in the body. It is asked about
// every answer, a successful one included unless it could not be read whole, and nil leaves the answer to
// the common rules. Its issue
// need not carry the wait the service asked for.
func Explain(explain func(Answer) *v1.Issue) Option {
	return func(s *Service) { s.explain = explain }
}

// New makes the service reached through client, http.DefaultClient when nil. It follows no redirect,
// repeats no request and logs nothing: an address or an error can carry a key.
func New(client *http.Client, options ...Option) *Service {
	if client == nil {
		client = http.DefaultClient
	}
	own := *client
	own.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	s := &Service{limit: defaultLimit}
	for _, option := range options {
		option(s)
	}
	s.client = resty.NewWithClient(&own).SetLogger(silent{}).
		SetResponseDoNotParse(true).
		// One byte more tells an answer of exactly the limit from a longer one.
		SetResponseBodyLimit(s.limit+1).
		// Without it Resty drops the body of a DELETE.
		SetMethodDeleteAllowPayload(true).
		// Resty offers deflate too and reads it as a bare stream, while servers send it wrapped in zlib.
		SetHeader("Accept-Encoding", "gzip").
		SetHeader("Accept", "application/json").
		SetHeader("User-Agent", "sphericon-integrations")
	return s
}

// Request starts a request of the service. Do sends it.
func (s *Service) Request(ctx context.Context) *resty.Request {
	return s.client.R().SetContext(ctx)
}

// Do sends the request and decodes the JSON of a successful answer into output, unless output is nil. The
// answer to a GET is JSON in any case: a page of a proxy is not the service's answer. Nor is an answer
// without a field that output tags `exchange:"required"`: a page of records that lacks its list would read
// as the end of them. Neither is a null where output is a list. An empty list is there; tag none that the
// service leaves out when it is empty. A tag is not looked for in the records of a list, nor in a struct that
// the answer leaves out of a pointer without a tag of its own.
// What went wrong at the service is the Answer's Issue. The error is the caller's own: its context
// ended, or the request could not be made.
func (s *Service) Do(request *resty.Request, method, address string, output any) (Answer, error) {
	ctx := request.Context()
	if output == nil && method == http.MethodGet {
		output = new(json.RawMessage)
	}
	traced, unsent := Trace(ctx)
	request.SetContext(traced)
	response, err := request.Execute(method, address)
	if response != nil && response.Body != nil {
		// The body is read below, so a failed Close loses nothing.
		defer func() { _ = response.Body.Close() }()
	}
	if response == nil || response.RawResponse == nil {
		if ctx.Err() != nil {
			return Answer{}, ctx.Err()
		}
		// An address that cannot be read fails with the same type as a request that got no answer.
		if failure, ok := errors.AsType[*url.Error](err); !ok || failure.Op == "parse" {
			return Answer{}, errRequest
		}
		answer := Answer{unsent: unsent()}
		answer.Issue = &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}
		return answer, nil
	}
	answer := Answer{Status: response.StatusCode(), Header: response.Header()}
	if err == nil {
		answer.Body, err = io.ReadAll(response.Body)
	}
	// An answer read whole stands, though the context ended right after it: it may accept a message.
	if err != nil && ctx.Err() != nil {
		return Answer{}, ctx.Err()
	}
	large := int64(len(answer.Body)) > s.limit
	if err != nil || large {
		answer.Body = nil
	}
	// Some services write a byte order mark before the JSON.
	answer.Body = bytes.TrimPrefix(answer.Body, []byte("\xef\xbb\xbf"))
	answer.Issue = s.read(answer, large, err != nil, output)
	return answer, nil
}

func (s *Service) read(answer Answer, large, cut bool, output any) *v1.Issue {
	issue := s.issue(answer, large, cut, output)
	if issue != nil && issue.GetRetryAfter() == nil {
		issue.RetryAfter = RetryAfter(answer.Header)
	}
	return issue
}

func (s *Service) issue(answer Answer, large, cut bool, output any) *v1.Issue {
	refused := func(kind v1.IssueKind) *v1.Issue { return &v1.Issue{Kind: kind} }
	succeeded := answer.Status >= 200 && answer.Status < 300
	switch {
	case succeeded && large:
		// The same request brings the same answer.
		return refused(v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED)
	case succeeded && cut:
		return refused(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)
	case s.explain != nil:
		if issue := s.explain(answer); issue != nil {
			return issue
		}
	}
	switch status := answer.Status; {
	case succeeded:
		nothing := s.noContent && status == http.StatusNoContent
		if output != nil && !nothing && (json.Unmarshal(answer.Body, output) != nil || incomplete(output)) {
			return refused(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)
		}
		return nil
	case status == http.StatusUnauthorized:
		return refused(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)
	case status == http.StatusForbidden:
		return refused(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED)
	case status == http.StatusTooManyRequests:
		return refused(v1.IssueKind_ISSUE_KIND_THROTTLED)
	case status == http.StatusRequestTimeout:
		return refused(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)
	// Someone has to pay the service's bill, or correct the address.
	case status == http.StatusPaymentRequired, status >= 300 && status < 400 && s.entered:
		return refused(v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED)
	case status >= 300 && status < 500:
		return refused(v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED)
	default:
		return refused(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)
	}
}

// incomplete says whether the answer decoded into output is without what it must have: the list it was
// to be, or a field that is tagged as required and is missing, null or empty of content.
func incomplete(output any) bool {
	value := reflect.ValueOf(output).Elem()
	return value.Kind() == reflect.Slice && value.IsNil() || lacks(value)
}

// lacks looks for a required field in a struct and in those within it, but not in the records of a list.
func lacks(value reflect.Value) bool {
	if value.Kind() == reflect.Pointer {
		return !value.IsNil() && lacks(value.Elem())
	}
	if value.Kind() != reflect.Struct {
		return false
	}
	for field, content := range value.Fields() {
		if field.Tag.Get("exchange") == "required" && content.IsZero() || lacks(content) {
			return true
		}
	}
	return false
}

// Trace tells, once a request made with the returned context has failed, whether it never found a
// connection: then the service has seen nothing of it. It is for a vendor's client, which makes its own
// requests; Do needs none.
func Trace(ctx context.Context) (traced context.Context, unsent func() bool) {
	var asked, connected atomic.Bool
	traced = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { asked.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	return traced, func() bool { return asked.Load() && !connected.Load() }
}

type silent struct{}

func (silent) Errorf(string, ...any) {}
func (silent) Warnf(string, ...any)  {}
func (silent) Debugf(string, ...any) {}
