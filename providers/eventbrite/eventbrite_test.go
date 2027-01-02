package eventbrite_test

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/eventbrite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	token         = "example-token"
	secret        = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	address       = "https://app.example.com/hooks/example"
	account       = "100"
	organizations = `{"organizations":[{"id":"100"}],"pagination":{"has_more_items":false}}`
	noHooks       = `{"webhooks":[],"pagination":{"has_more_items":false}}`
	noAttendees   = `{"attendees":[],"pagination":{"has_more_items":false}}`
)

var credentials = map[string]string{"privateToken": token}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

var (
	event = object{
		"id": "900", "organization_id": account, "name": object{"text": "Meetup"},
		"start": object{"utc": "2026-12-28T15:00:00Z"}, "end": object{"utc": "2026-12-28T17:00:00Z"},
	}
	buyer = object{"email": "Jordan@example.com", "first_name": "Jordan", "last_name": "Rivera", "status": "placed"}
)

type reply struct {
	status int
	body   string
}

// service answers "METHOD /path", the last reply of a key again and again.
type service struct {
	mutex   sync.Mutex
	replies map[string][]reply
	sent    []string
	queries map[string][]url.Values
	bodies  []string
}

func newService() *service {
	return &service{replies: map[string][]reply{
		"GET /users/me/organizations/":      {{200, organizations}},
		"GET /organizations/100/webhooks/":  {{200, noHooks}},
		"GET /organizations/100/attendees/": {{200, noAttendees}},
		"POST /organizations/100/webhooks/": {{200, `{}`}},
	}, queries: map[string][]url.Values{}}
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "www.eventbriteapi.com" || req.Header.Get("Authorization") != "Bearer "+token {
		return nil, fmt.Errorf("unexpected host or token")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v3")
	s.sent = append(s.sent, call)
	s.queries[call] = append(s.queries[call], req.URL.Query())
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		s.bodies = append(s.bodies, string(body))
	}
	got := reply{404, `{"error":"NOT_FOUND"}`}
	if replies := s.replies[call]; len(replies) != 0 {
		got = replies[0]
		if len(replies) > 1 {
			s.replies[call] = replies[1:]
		}
	}
	header := http.Header{}
	if got.status >= 300 && got.status < 400 {
		header.Set("Location", "https://elsewhere.example.com/")
	}
	return &http.Response{StatusCode: got.status, Header: header, Body: io.NopCloser(strings.NewReader(got.body)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with a service of its own.
func each(t *testing.T, fresh func() *service, run func(t *testing.T, executor integrations.Executor, s *service)) {
	t.Helper()
	for _, mode := range []string{"embedded", "remote"} {
		t.Run(mode, func(t *testing.T) {
			s := fresh()
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(eventbrite.New(&http.Client{Transport: s})))
			var executor integrations.Executor = registry
			if mode == "remote" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, s)
		})
	}
}

// attendee is the ticket of testdata after changes.
func attendee(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	body, err := os.ReadFile("testdata/attendee.json")
	require.NoError(t, err)
	if len(changes) == 0 {
		return string(body)
	}
	return jsontest.Edit(t, string(body), changes...)
}

// ordered is a ticket with its order.
func ordered(t *testing.T, ticket string) string {
	t.Helper()
	return jsontest.Edit(t, ticket, jsontest.Add("/order", buyer))
}

// expanded is a ticket with its order and event.
func expanded(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	return jsontest.Edit(t, ordered(t, attendee(t, changes...)), jsontest.Add("/event", event))
}

func raw(tickets []string) []json.RawMessage {
	all := make([]json.RawMessage, len(tickets))
	for i, ticket := range tickets {
		all[i] = json.RawMessage(ticket)
	}
	return all
}

func order(tickets ...string) string {
	placed := maps.Clone(buyer)
	placed["id"], placed["created"], placed["event"], placed["attendees"] = "700", "2026-12-20T10:00:00Z", event, raw(tickets)
	return jsontest.Of(placed)
}

// guest is a second ticket with the buyer's address, under the guest's name.
func guest(t *testing.T, changes ...jsontest.Change) string {
	t.Helper()
	return attendee(t, append([]jsontest.Change{jsontest.Replace("/id", "502"), jsontest.Replace("/profile/first_name", "Guest")}, changes...)...)
}

func delivery(action, path, with string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: eventbrite.ID, SettingsVersion: 1}, Method: http.MethodPost,
		Url:      address + "?" + url.Values{"token": {with}}.Encode(),
		Settings: map[string]string{"webhookToken": secret},
		Body:     []byte(jsontest.Of(object{"api_url": "https://www.eventbriteapi.com/v3/" + path, "config": object{"action": action}})),
	}
}

func verify(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), req)
	require.NoError(t, err)
	return response
}

// referred is the one record a delivery names.
func referred(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.NotificationReference {
	t.Helper()
	references := verify(t, executor, req).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	return references[0]
}

func reference(t *testing.T, executor integrations.Executor, action, path string) *v1.NotificationReference {
	t.Helper()
	return referred(t, executor, delivery(action, path, secret))
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference, bound string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: eventbrite.ID, SettingsVersion: 1, Id: bound, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	require.NoError(t, err)
	return response
}

// tracked are "action email" of each event, the address in small letters.
func tracked(response *v1.ResolveNotificationResponse) []string {
	var got []string
	for _, item := range response.GetOperations().GetItems() {
		if item.GetTrack() != nil {
			got = append(got, item.GetTrack().GetAction()+" "+strings.ToLower(item.GetEmail()))
		}
	}
	return got
}

func TestCallbackOutcomes(t *testing.T) {
	for name, one := range map[string]struct {
		req  *v1.VerifyCallbackRequest
		want v1.CallbackOutcome
	}{
		"wrong token":   {delivery("order.placed", "orders/700/", "another"), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"no token":      {delivery("order.placed", "orders/700/", ""), v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC},
		"test":          {delivery("test", "orders/700/", secret), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED},
		"a path":        {delivery("order.placed", "../../orders/700/", secret), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"wrong object":  {delivery("order.placed", "events/900/attendees/501/", secret), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"a query":       {delivery("order.placed", "orders/700/?a=b", secret), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED},
		"barcode named": {delivery("barcode.checked_in", "events/900/attendees/501/", secret), v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, newService, func(t *testing.T, executor integrations.Executor, _ *service) {
				assert.Equal(t, one.want, verify(t, executor, one.req).GetOutcome())
			})
		})
	}
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"webhookToken": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, newService, func(t *testing.T, executor integrations.Executor, _ *service) {
				// The address carries the empty token, which is all that an empty secret asks of it.
				req := delivery("order.placed", "orders/700/", "")
				req.Settings = settings
				reply := verify(t, executor, req)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, reply.GetOutcome())
				assert.Nil(t, reply.GetBusinessEvents())
			})
		})
	}
}

func TestCallbackReferences(t *testing.T) {
	body, err := os.ReadFile("testdata/order_placed.json")
	require.NoError(t, err)
	each(t, newService, func(t *testing.T, executor integrations.Executor, _ *service) {
		sent := delivery("", "", secret)
		sent.Body = body
		first := referred(t, executor, sent)
		assert.Equal(t, "700", first.GetId())
		assert.Equal(t, first.GetDeliveryId(), referred(t, executor, sent).GetDeliveryId())

		placed := reference(t, executor, "order.placed", "orders/700/")
		updated := reference(t, executor, "order.updated", "orders/700/")
		assert.Equal(t, "order.placed", updated.GetKind())
		assert.NotEqual(t, placed.GetDeliveryId(), updated.GetDeliveryId())
		assert.NotEqual(t, updated.GetDeliveryId(), reference(t, executor, "order.updated", "orders/700/").GetDeliveryId())

		one := reference(t, executor, "attendee.updated", "events/900/attendees/501/")
		assert.Equal(t, "900/501", one.GetId())
		assert.NotEqual(t, one.GetDeliveryId(), reference(t, executor, "attendee.updated", "events/900/attendees/501/").GetDeliveryId())
	})
}

func TestResolve(t *testing.T) {
	const jordan = " jordan@example.com"
	canceled := jsontest.Replace("/cancelled", true)
	status := func(value string) jsontest.Change { return jsontest.Replace("/status", value) }
	barcode := func(value string) jsontest.Change { return jsontest.Replace("/barcodes/0/status", value) }
	email := func(value string) jsontest.Change { return jsontest.Replace("/profile/email", value) }
	for name, one := range map[string]struct {
		action, path  string
		order, ticket string
		want          []string
	}{
		"guests under the buyer's address are one person": {action: "order.placed", path: "orders/700/",
			order: order(guest(t), attendee(t), attendee(t, email("sam@example.com"), jsontest.Replace("/id", "503"))),
			want:  []string{"Ticket Purchased" + jordan, "Ticket Purchased sam@example.com"}},
		"a guest without an address is the buyer": {action: "order.placed", path: "orders/700/",
			order: order(attendee(t, email("Info Requested"))), want: []string{"Ticket Purchased" + jordan}},
		"refunded in part": {action: "attendee.updated", path: "events/900/attendees/501/",
			ticket: expanded(t, jsontest.Replace("/refunded", true)), want: []string{"Ticket Purchased" + jordan}},
		"refunded barcode": {action: "order.refunded", path: "orders/700/",
			order: order(attendee(t, barcode("refunded"))), want: []string{"Ticket Canceled" + jordan}},
		"not attending, no flag": {action: "order.refunded", path: "orders/700/",
			order: order(attendee(t, status("Not Attending"))), want: []string{"Ticket Canceled" + jordan}},
		"deleted ticket": {action: "attendee.updated", path: "events/900/attendees/501/",
			ticket: expanded(t, status("Deleted")), order: order(attendee(t, status("Deleted"))),
			want: []string{"Ticket Canceled" + jordan}},
		"updated order": {action: "order.updated", path: "orders/700/", order: order(attendee(t)),
			want: []string{"Ticket Purchased" + jordan}},
		"unpaid": {action: "order.placed", path: "orders/700/", order: order(attendee(t, status("Unpaid")))},
		"one of two tickets refunded": {action: "order.refunded", path: "orders/700/",
			order: order(attendee(t), guest(t, canceled))},
		"all refunded": {action: "order.refunded", path: "orders/700/",
			order: order(attendee(t, canceled), guest(t, canceled)), want: []string{"Ticket Canceled" + jordan}},
		"ticket canceled": {action: "attendee.updated", path: "events/900/attendees/501/",
			ticket: expanded(t, canceled), order: order(attendee(t, canceled)), want: []string{"Ticket Canceled" + jordan}},
		"ticket canceled, another held": {action: "attendee.updated", path: "events/900/attendees/501/",
			ticket: expanded(t, canceled), order: order(attendee(t, canceled), guest(t))},
		"checked in": {action: "attendee.checked_in", path: "events/900/attendees/501/",
			ticket: expanded(t, jsontest.Replace("/checked_in", true), barcode("used")), want: []string{"Event Attended" + jordan}},
		"checked out": {action: "attendee.checked_in", path: "events/900/attendees/501/", ticket: expanded(t)},
		"another organization": {action: "attendee.updated", path: "events/900/attendees/501/",
			ticket: jsontest.Edit(t, expanded(t), jsontest.Replace("/event/organization_id", "200"))},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := newService()
				s.replies["GET /orders/700/"] = []reply{{200, one.order}}
				s.replies["GET /events/900/attendees/501/"] = []reply{{200, one.ticket}}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				got := resolve(t, executor, reference(t, executor, one.action, one.path), account)
				assert.Equal(t, one.want, tracked(got))
				if one.want == nil {
					items := got.GetOperations().GetItems()
					require.Len(t, items, 1)
					assert.NotEmpty(t, items[0].GetIgnore().GetReason())
				}
			})
		})
	}
}

func TestResolvedEvent(t *testing.T) {
	each(t, func() *service {
		s := newService()
		s.replies["GET /orders/700/"] = []reply{{200, order(guest(t), attendee(t))}}
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		items := resolve(t, executor, reference(t, executor, "order.placed", "orders/700/"), account).GetOperations().GetItems()
		require.Len(t, items, 2)
		identify, track := items[0], items[1]
		// The id holds a digest in place of the address.
		assert.Regexp(t, `^eventbrite-700-[0-9a-f]{32}-purchased$`, track.GetMessageId())
		assert.Empty(t, track.GetUserId())
		assert.Equal(t, "2026-12-20T10:00:00Z", track.GetOccurredAt().AsTime().Format(time.RFC3339))
		jsontest.Same(t, track.GetTrack().GetPropertiesJson(), `{"attendeeId":"501","endTime":"2026-12-28T17:00:00Z","eventId":"900",
			"eventName":"Meetup","orderId":"700","startTime":"2026-12-28T15:00:00Z","ticketClassName":"General"}`)
		jsontest.Same(t, identify.GetIdentify().GetTraitsJson(), `{"email":"jordan@example.com","firstName":"Jordan","lastName":"Rivera"}`)
	})
}

func TestLargeOrder(t *testing.T) {
	for addresses, want := range map[int]struct{ operations, events int }{50: {100, 50}, 80: {80, 80}, 130: {100, 100}} {
		t.Run(strconv.Itoa(addresses)+" addresses", func(t *testing.T) {
			var tickets []string
			for i := range addresses {
				tickets = append(tickets, attendee(t,
					jsontest.Replace("/profile/email", fmt.Sprintf("guest%d@example.com", i)), jsontest.Replace("/id", strconv.Itoa(1000+i))))
			}
			each(t, func() *service {
				s := newService()
				s.replies["GET /orders/700/"] = []reply{{200, order(tickets...)}}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				got := resolve(t, executor, reference(t, executor, "order.placed", "orders/700/"), account)
				assert.Len(t, got.GetOperations().GetItems(), want.operations)
				assert.Len(t, tracked(got), want.events)
			})
		})
	}
}

func TestImportRefusedContinuation(t *testing.T) {
	page := reply{200, `{"attendees":[],"pagination":{"has_more_items":true,"continuation":"NEXT"}}`}
	refused := reply{400, `{"error":"BAD_CONTINUATION_TOKEN"}`}
	each(t, func() *service {
		s := newService()
		s.replies["GET /organizations/100/attendees/"] = []reply{page, refused, page, refused}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		var checkpoint []byte
		for range 3 {
			got := read(t, executor, importRequest("attendees", "all", checkpoint, nil))
			require.Nil(t, got.GetIssue())
			require.False(t, got.GetComplete())
			checkpoint = got.GetCheckpoint()
		}
		// The executor keeps the adapter's own error to itself. The fourth read is the one refused again.
		_, err := executor.ReadImportPage(t.Context(), importRequest("attendees", "all", checkpoint, nil))
		require.ErrorContains(t, err, "failed")
		var continuations []string
		for _, query := range s.queries["GET /organizations/100/attendees/"] {
			continuations = append(continuations, query.Get("continuation"))
		}
		assert.Equal(t, []string{"", "NEXT", "", "NEXT"}, continuations)
	})
}

func TestResolveRefusals(t *testing.T) {
	for name, one := range map[string]struct {
		answer  reply
		bound   string
		ignored v1.NotificationIgnoreReason
		issue   v1.IssueKind
	}{
		"deleted": {answer: reply{404, `{}`}, bound: account, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"bad request": {answer: reply{400, `{"error":"INVALID_ARGUMENT"}`}, bound: account,
			ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"bad token":       {answer: reply{400, `{"error":"INVALID_AUTH"}`}, bound: account, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"another account": {bound: "200", issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"throttled":       {answer: reply{429, ``}, bound: account, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := newService()
				s.replies["GET /orders/700/"] = []reply{one.answer}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				got := resolve(t, executor, reference(t, executor, "order.placed", "orders/700/"), one.bound)
				assert.Equal(t, one.issue, got.GetIssue().GetKind())
				assert.Equal(t, one.ignored, got.GetIgnored())
			})
		})
	}
}

func importRequest(stream, mode string, checkpoint []byte, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account:  &v1.Account{ProviderId: eventbrite.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)},
		StreamId: stream, SyncMode: mode, Checkpoint: checkpoint, Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, req *v1.ReadImportPageRequest) *v1.ReadImportPageResponse {
	t.Helper()
	response, err := executor.ReadImportPage(t.Context(), req)
	require.NoError(t, err)
	return response
}

func attendees(pagination object, tickets ...string) string {
	return jsontest.Of(object{"attendees": raw(tickets), "pagination": pagination})
}

func TestImportOfPeople(t *testing.T) {
	first := attendees(object{"has_more_items": true, "continuation": "NEXT"},
		ordered(t, guest(t)), ordered(t, attendee(t)),
		attendee(t, jsontest.Replace("/profile/email", "Info Requested"), jsontest.Replace("/id", "504")),
		attendee(t, jsontest.Replace("/cancelled", true)),
		attendee(t, jsontest.Replace("/changed", "2026-12-22T00:00:00Z"), jsontest.Replace("/profile/email", "late@example.com")))
	each(t, func() *service {
		s := newService()
		s.replies["GET /organizations/100/attendees/"] = []reply{{200, first}, {200, noAttendees}}
		return s
	}, func(t *testing.T, executor integrations.Executor, s *service) {
		window := &v1.ImportReadWindow{UpdatedFrom: "2026-12-21T10:00:00Z", UpdatedUntil: "2026-12-22T00:00:00Z"}
		page := read(t, executor, importRequest("attendees", "all", nil, window))
		assert.False(t, page.GetComplete())
		require.Len(t, page.GetOperations(), 2)
		customer := page.GetOperations()[0].GetCustomer()
		assert.Equal(t, "jordan@example.com", customer.GetEmail())
		assert.Equal(t, "Jordan", customer.GetFirstName())
		assert.NotEmpty(t, customer.GetExternalId())
		assert.Nil(t, customer.GetEmailSubscription())
		assert.Equal(t, "504", page.GetOperations()[1].GetSkipped().GetExternalId())
		assert.True(t, read(t, executor, importRequest("attendees", "all", page.GetCheckpoint(), window)).GetComplete())
		assert.Equal(t, []url.Values{
			{"changed_since": {"2026-12-21T10:00:00Z"}, "expand": {"order"}},
			{"changed_since": {"2026-12-21T10:00:00Z"}, "expand": {"order"}, "continuation": {"NEXT"}},
		}, s.queries["GET /organizations/100/attendees/"])
		other := importRequest("attendees", "all", nil, nil)
		other.Account.Id = "200"
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, read(t, executor, other).GetIssue().GetKind())
	})
}

func TestImportOfTickets(t *testing.T) {
	used := ordered(t, attendee(t, jsontest.Replace("/barcodes/0/status", "used")))
	each(t, func() *service {
		s := newService()
		s.replies["GET /organizations/100/attendees/"] = []reply{{200, attendees(object{}, used, ordered(t, guest(t)))}}
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		history := read(t, executor, importRequest("tickets", "backfill", nil, &v1.ImportReadWindow{OccurredBefore: "2026-12-25T00:00:00Z"}))
		var actions []string
		for _, operation := range history.GetOperations() {
			actions = append(actions, operation.GetEvent().GetTrack().GetAction())
		}
		assert.True(t, history.GetComplete())
		assert.Equal(t, []string{"Ticket Purchased", "Event Attended"}, actions)
		// The end is exclusive.
		bounded := read(t, executor, importRequest("tickets", "backfill", nil, &v1.ImportReadWindow{OccurredBefore: "2026-12-20T10:00:00Z"}))
		assert.Nil(t, bounded.GetIssue())
		assert.Empty(t, bounded.GetOperations())
	})
}

func check(t *testing.T, executor integrations.Executor, values map[string]string, bound string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: eventbrite.ID, SettingsVersion: 1, Id: bound, Access: integrations.ByCredentials(values)},
	})
	require.NoError(t, err)
	return response
}

func TestOrganizations(t *testing.T) {
	for name, one := range map[string]struct {
		entered, bound, account string
		issue                   v1.IssueKind
	}{
		"several":       {issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"entered":       {entered: "200", account: "200"},
		"bound":         {bound: "200", account: "200"},
		"not a member":  {entered: "300", issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"lost the bond": {bound: "300", issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func() *service {
				s := newService()
				s.replies["GET /users/me/organizations/"] = []reply{
					{200, `{"organizations":[{"id":"100"}],"pagination":{"has_more_items":true,"continuation":"NEXT"}}`},
					{200, `{"organizations":[{"id":"200"}],"pagination":{"has_more_items":false}}`},
				}
				s.replies["GET /organizations/200/webhooks/"] = []reply{{200, noHooks}}
				return s
			}, func(t *testing.T, executor integrations.Executor, _ *service) {
				got := check(t, executor, map[string]string{"privateToken": token, "organizationId": one.entered}, one.bound)
				assert.Equal(t, one.issue, got.GetIssue().GetKind())
				assert.Equal(t, one.account, got.GetAccountId())
			})
		})
	}
}

func TestARefusedRequest(t *testing.T) {
	each(t, func() *service {
		s := newService()
		s.replies["GET /users/me/organizations/"] = []reply{{404, `<p>jordan@example.com ` + token}}
		return s
	}, func(t *testing.T, executor integrations.Executor, _ *service) {
		got := check(t, executor, credentials, "")
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, got.GetIssue().GetKind())
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNKNOWN, got.GetAccess())
		assert.NotContains(t, got.String(), token)
		assert.NotContains(t, got.String(), "jordan@example.com")
		page := read(t, executor, importRequest("attendees", "all", nil, nil))
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED, page.GetIssue().GetKind())
	})
}

func TestSubscription(t *testing.T) {
	// A check-in is listed under the name of the barcode.
	actions := list{"order.placed", "order.refunded", "order.updated", "attendee.updated", "barcode.checked_in"}
	hook := func(id, endpoint string, actions list) object {
		return object{"id": id, "endpoint_url": endpoint, "actions": actions}
	}
	hooks := jsontest.Of(object{"pagination": object{}, "webhooks": list{
		hook("1", address+"?token="+secret, actions),
		hook("2", address+"?token=old", actions),
		hook("3", "https://other.example.com/?token=x", list{}),
	}})
	each(t, newService, func(t *testing.T, executor integrations.Executor, s *service) {
		set := func(active bool, to string, settings map[string]string) *v1.TopicSubscriptionResponse {
			response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
				Account: &v1.Account{ProviderId: eventbrite.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "tickets", Url: to,
				Active: active, VerificationSettings: settings,
			})
			require.NoError(t, err)
			return response
		}
		made := set(true, address+"?a=b", map[string]string{"webhookToken": secret})
		assert.Nil(t, made.GetIssue())
		assert.Empty(t, made.GetVerificationSettings())
		require.Len(t, s.bodies, 1)
		jsontest.Same(t, []byte(s.bodies[0]), jsontest.Of(object{
			"endpoint_url": address + "?a=b&token=" + secret,
			"actions":      "order.placed,order.refunded,order.updated,attendee.updated,attendee.checked_in",
		}))

		s.replies["GET /organizations/100/webhooks/"] = []reply{{200, hooks}}
		s.replies["DELETE /webhooks/2/"] = []reply{{200, `{"success":true}`}}
		s.sent = nil
		again := set(true, address, map[string]string{"webhookToken": secret})
		assert.Nil(t, again.GetIssue())
		assert.Empty(t, again.GetVerificationSettings())
		assert.Equal(t, []string{"GET /users/me/organizations/", "GET /organizations/100/webhooks/", "DELETE /webhooks/2/"}, s.sent)

		s.sent = nil
		assert.Nil(t, set(false, address, nil).GetIssue())
		assert.Equal(t, []string{
			"GET /users/me/organizations/", "GET /organizations/100/webhooks/", "DELETE /webhooks/2/", "DELETE /webhooks/1/",
		}, s.sent)
	})
}

func TestSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(eventbrite.New(&http.Client{Transport: newService()})))
	integrationstest.SettingsVersions(t, registry, eventbrite.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, check(t, executor, example.Account, "").GetAccess())
	})
}

func TestImportOfAPageWithoutItsList(t *testing.T) {
	each(t, newService, func(t *testing.T, executor integrations.Executor, s *service) {
		s.replies["GET /organizations/100/attendees/"] = []reply{{200, `{"pagination":{"has_more_items":false}}`}}
		missing := read(t, executor, importRequest("attendees", "all", nil, nil))
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, missing.GetIssue().GetKind())
		assert.False(t, missing.GetComplete())
		s.replies["GET /organizations/100/attendees/"] = []reply{{200, noAttendees}}
		empty := read(t, executor, importRequest("attendees", "all", nil, nil))
		assert.Nil(t, empty.GetIssue())
		assert.True(t, empty.GetComplete())
	})
}
