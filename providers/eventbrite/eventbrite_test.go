package eventbrite_test

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/eventbrite"
)

const (
	token         = "example-token"
	secret        = "ABCDEFGHIJKLMNOPQRSTUVWX23"
	address       = "https://app.example.com/hooks/example"
	account       = "100"
	organizations = `{"organizations":[{"id":"100"}],"pagination":{"has_more_items":false}}`
	noHooks       = `{"webhooks":[],"pagination":{"has_more_items":false}}`
	noAttendees   = `{"attendees":[],"pagination":{"has_more_items":false}}`
	event         = `"event":{"id":"900","organization_id":"100","name":{"text":"Meetup"},"start":{"utc":"2026-12-28T15:00:00Z"},"end":{"utc":"2026-12-28T17:00:00Z"}}`
	buyer         = `"email":"Jordan@example.com","first_name":"Jordan","last_name":"Rivera","status":"placed"`
)

var credentials = map[string]string{"privateToken": token}

type reply struct {
	status int
	body   string
}

// service answers "METHOD /path", the last reply of a key again and again.
type service struct {
	mutex   sync.Mutex
	replies map[string][]reply
	sent    []string
	queries map[string][]string
	bodies  []string
}

func newService() *service {
	return &service{replies: map[string][]reply{
		"GET /users/me/organizations/":      {{200, organizations}},
		"GET /organizations/100/webhooks/":  {{200, noHooks}},
		"GET /organizations/100/attendees/": {{200, noAttendees}},
		"POST /organizations/100/webhooks/": {{200, `{}`}},
	}, queries: map[string][]string{}}
}

func (s *service) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "www.eventbriteapi.com" || req.Header.Get("Authorization") != "Bearer "+token {
		return nil, fmt.Errorf("unexpected host or token")
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	call := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v3")
	s.sent = append(s.sent, call)
	s.queries[call] = append(s.queries[call], req.URL.RawQuery)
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

func (s *service) executors(t *testing.T) map[string]integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(eventbrite.New(&http.Client{Transport: s})); err != nil {
		t.Fatal(err)
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

// attendee is the ticket of testdata with each pair of old and new text replaced.
func attendee(t *testing.T, replacements ...string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/attendee.json")
	if err != nil {
		t.Fatal(err)
	}
	return strings.NewReplacer(replacements...).Replace(string(body))
}

// expanded is a ticket with its order and event.
func expanded(t *testing.T, replacements ...string) string {
	t.Helper()
	return strings.Replace(attendee(t, replacements...), "{", `{"order":{`+buyer+`},`+event+`,`, 1)
}

func order(tickets ...string) string {
	return `{"id":"700","created":"2026-12-20T10:00:00Z",` + buyer + `,` + event + `,"attendees":[` + strings.Join(tickets, ",") + `]}`
}

// guest is a second ticket with the buyer's address, under the guest's name.
func guest(t *testing.T, replacements ...string) string {
	t.Helper()
	return attendee(t, append([]string{`"501"`, `"502"`, `"first_name": "Jordan"`, `"first_name": "Guest"`}, replacements...)...)
}

func delivery(action, object, with string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: eventbrite.ID, SettingsVersion: 1}, Method: http.MethodPost, Url: address + "?token=" + with,
		Settings: map[string]string{"webhookToken": secret},
		Body:     []byte(`{"api_url":"https://www.eventbriteapi.com/v3/` + object + `","config":{"action":"` + action + `"}}`),
	}
}

func verify(t *testing.T, executor integrations.Executor, req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func reference(t *testing.T, executor integrations.Executor, action, object string) *v1.NotificationReference {
	t.Helper()
	response := verify(t, executor, delivery(action, object, secret))
	references := response.GetBusinessEvents().GetNotificationReferences()
	if len(references) != 1 {
		t.Fatalf("response %v", response)
	}
	return references[0]
}

func resolve(t *testing.T, executor integrations.Executor, ref *v1.NotificationReference, bound string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: eventbrite.ID, SettingsVersion: 1, Id: bound, Access: integrations.ByCredentials(credentials)}, Reference: ref,
	})
	if err != nil {
		t.Fatal(err)
	}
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

func TestCallbacks(t *testing.T) {
	body, err := os.ReadFile("testdata/order_placed.json")
	if err != nil {
		t.Fatal(err)
	}
	for kind, executor := range newService().executors(t) {
		sent := delivery("", "", secret)
		sent.Body = body
		first := verify(t, executor, sent).GetBusinessEvents().GetNotificationReferences()
		again := verify(t, executor, sent).GetBusinessEvents().GetNotificationReferences()
		if len(first) != 1 || first[0].GetId() != "700" || first[0].GetDeliveryId() != again[0].GetDeliveryId() {
			t.Errorf("%s: %v", kind, first)
		}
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
			if got := verify(t, executor, one.req).GetOutcome(); got != one.want {
				t.Errorf("%s %s: %v", kind, name, got)
			}
		}
		placed := reference(t, executor, "order.placed", "orders/700/")
		updated := reference(t, executor, "order.updated", "orders/700/")
		if updated.GetKind() != "order.placed" || updated.GetDeliveryId() == placed.GetDeliveryId() ||
			updated.GetDeliveryId() == reference(t, executor, "order.updated", "orders/700/").GetDeliveryId() {
			t.Errorf("%s: %v %v", kind, placed, updated)
		}
		one := reference(t, executor, "attendee.updated", "events/900/attendees/501/")
		two := reference(t, executor, "attendee.updated", "events/900/attendees/501/")
		if one.GetId() != "900/501" || one.GetDeliveryId() == two.GetDeliveryId() {
			t.Errorf("%s: %v %v", kind, one, two)
		}
	}
}

func TestResolve(t *testing.T) {
	const jordan = " jordan@example.com"
	canceled := []string{`"cancelled": false`, `"cancelled": true`}
	other := []string{"jordan@example.com", "sam@example.com", `"501"`, `"503"`}
	for name, one := range map[string]struct {
		action, object string
		order, ticket  string
		want           []string
	}{
		"guests under the buyer's address are one person": {action: "order.placed", object: "orders/700/",
			order: order(guest(t), attendee(t), attendee(t, other...)),
			want:  []string{"Ticket Purchased" + jordan, "Ticket Purchased sam@example.com"}},
		"a guest without an address is the buyer": {action: "order.placed", object: "orders/700/",
			order: order(attendee(t, "jordan@example.com", "Info Requested")), want: []string{"Ticket Purchased" + jordan}},
		"refunded in part": {action: "attendee.updated", object: "events/900/attendees/501/",
			ticket: expanded(t, `"refunded": false`, `"refunded": true`), want: []string{"Ticket Purchased" + jordan}},
		"refunded barcode": {action: "order.refunded", object: "orders/700/",
			order: order(attendee(t, `"unused"`, `"refunded"`)), want: []string{"Ticket Canceled" + jordan}},
		"not attending, no flag": {action: "order.refunded", object: "orders/700/",
			order: order(attendee(t, `"Attending"`, `"Not Attending"`)), want: []string{"Ticket Canceled" + jordan}},
		"deleted ticket": {action: "attendee.updated", object: "events/900/attendees/501/",
			ticket: expanded(t, `"Attending"`, `"Deleted"`), order: order(attendee(t, `"Attending"`, `"Deleted"`)),
			want: []string{"Ticket Canceled" + jordan}},
		"updated order": {action: "order.updated", object: "orders/700/", order: order(attendee(t)),
			want: []string{"Ticket Purchased" + jordan}},
		"unpaid": {action: "order.placed", object: "orders/700/", order: order(attendee(t, `"Attending"`, `"Unpaid"`))},
		"one of two tickets refunded": {action: "order.refunded", object: "orders/700/",
			order: order(attendee(t), guest(t, canceled...))},
		"all refunded": {action: "order.refunded", object: "orders/700/",
			order: order(attendee(t, canceled...), guest(t, canceled...)), want: []string{"Ticket Canceled" + jordan}},
		"ticket canceled": {action: "attendee.updated", object: "events/900/attendees/501/",
			ticket: expanded(t, canceled...), order: order(attendee(t, canceled...)), want: []string{"Ticket Canceled" + jordan}},
		"ticket canceled, another held": {action: "attendee.updated", object: "events/900/attendees/501/",
			ticket: expanded(t, canceled...), order: order(attendee(t, canceled...), guest(t))},
		"checked in": {action: "attendee.checked_in", object: "events/900/attendees/501/",
			ticket: expanded(t, `"checked_in": false`, `"checked_in": true`, `"unused"`, `"used"`), want: []string{"Event Attended" + jordan}},
		"checked out": {action: "attendee.checked_in", object: "events/900/attendees/501/", ticket: expanded(t)},
		"another organization": {action: "attendee.updated", object: "events/900/attendees/501/",
			ticket: strings.Replace(expanded(t), `"organization_id":"100"`, `"organization_id":"200"`, 1)},
	} {
		s := newService()
		s.replies["GET /orders/700/"] = []reply{{200, one.order}}
		s.replies["GET /events/900/attendees/501/"] = []reply{{200, one.ticket}}
		for kind, executor := range s.executors(t) {
			got := resolve(t, executor, reference(t, executor, one.action, one.object), account)
			if !slices.Equal(tracked(got), one.want) || (one.want == nil && got.GetOperations().GetItems()[0].GetIgnore() == nil) {
				t.Errorf("%s %s: %v", kind, name, got)
			}
		}
	}
}

func TestResolvedEvent(t *testing.T) {
	s := newService()
	s.replies["GET /orders/700/"] = []reply{{200, order(guest(t), attendee(t))}}
	for kind, executor := range s.executors(t) {
		items := resolve(t, executor, reference(t, executor, "order.placed", "orders/700/"), account).GetOperations().GetItems()
		if len(items) != 2 {
			t.Fatalf("%s: %v", kind, items)
		}
		track := items[1]
		if !strings.HasPrefix(track.GetMessageId(), "eventbrite-700-") || !strings.HasSuffix(track.GetMessageId(), "-purchased") ||
			strings.Contains(track.GetMessageId(), "@") || track.GetUserId() != "" ||
			track.GetOccurredAt().AsTime().Format(time.RFC3339) != "2026-12-20T10:00:00Z" {
			t.Errorf("%s: %v", kind, track)
		}
		const properties = `{"attendeeId":"501","endTime":"2026-12-28T17:00:00Z","eventId":"900","eventName":"Meetup","orderId":"700","startTime":"2026-12-28T15:00:00Z","ticketClassName":"General"}`
		if got := string(track.GetTrack().GetPropertiesJson()); got != properties {
			t.Errorf("%s: %s", kind, got)
		}
		if got := string(items[0].GetIdentify().GetTraitsJson()); got != `{"email":"jordan@example.com","firstName":"Jordan","lastName":"Rivera"}` {
			t.Errorf("%s: %s", kind, got)
		}
	}
}

func TestLargeOrder(t *testing.T) {
	for addresses, want := range map[int][2]int{50: {100, 50}, 80: {80, 80}, 130: {100, 100}} {
		var tickets []string
		for i := range addresses {
			tickets = append(tickets, attendee(t, "jordan@example.com", fmt.Sprintf("guest%d@example.com", i), `"501"`, fmt.Sprintf(`"%d"`, 1000+i)))
		}
		s := newService()
		s.replies["GET /orders/700/"] = []reply{{200, order(tickets...)}}
		for kind, executor := range s.executors(t) {
			got := resolve(t, executor, reference(t, executor, "order.placed", "orders/700/"), account)
			if items := got.GetOperations().GetItems(); len(items) != want[0] || len(tracked(got)) != want[1] {
				t.Errorf("%s %d addresses: %d operations, %d events", kind, addresses, len(items), len(tracked(got)))
			}
		}
	}
}

func TestImportRefusedContinuation(t *testing.T) {
	page := reply{200, `{"attendees":[],"pagination":{"has_more_items":true,"continuation":"NEXT"}}`}
	refused := reply{400, `{"error":"BAD_CONTINUATION_TOKEN"}`}
	for _, kind := range []string{"embedded", "remote"} {
		s := newService()
		s.replies["GET /organizations/100/attendees/"] = []reply{page, refused, page, refused}
		executor := s.executors(t)[kind]
		var checkpoint []byte
		for i := range 3 {
			got, err := executor.ReadImportPage(t.Context(), importRequest("attendees", "all", checkpoint, nil))
			if err != nil || got.GetIssue().GetKind() != 0 || got.GetComplete() {
				t.Fatalf("%s page %d: %v %v", kind, i, got, err)
			}
			checkpoint = got.GetCheckpoint()
		}
		if queries := s.queries["GET /organizations/100/attendees/"]; strings.Contains(queries[2], "continuation") {
			t.Errorf("%s: did not start again: %v", kind, queries)
		}
		if got, err := executor.ReadImportPage(t.Context(), importRequest("attendees", "all", checkpoint, nil)); err == nil {
			t.Errorf("%s: refused twice: %v", kind, got)
		}
	}
}

func TestResolveRefusals(t *testing.T) {
	for name, one := range map[string]struct {
		answer  reply
		bound   string
		ignored v1.NotificationIgnoreReason
		issue   v1.IssueKind
	}{
		"deleted":         {answer: reply{404, `{}`}, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"bad request":     {answer: reply{400, `{"error":"INVALID_ARGUMENT"}`}, ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND},
		"bad token":       {answer: reply{400, `{"error":"INVALID_AUTH"}`}, issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"another account": {bound: "200", issue: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"throttled":       {answer: reply{429, ``}, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		s := newService()
		s.replies["GET /orders/700/"] = []reply{one.answer}
		bound := one.bound
		if bound == "" {
			bound = account
		}
		for kind, executor := range s.executors(t) {
			got := resolve(t, executor, reference(t, executor, "order.placed", "orders/700/"), bound)
			if got.GetIssue().GetKind() != one.issue || got.GetIgnored() != one.ignored {
				t.Errorf("%s %s: %v", kind, name, got)
			}
		}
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
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestImport(t *testing.T) {
	withOrder := func(ticket string) string { return strings.Replace(ticket, "{", `{"order":{`+buyer+`},`, 1) }
	first := `{"attendees":[` + strings.Join([]string{
		withOrder(guest(t)), withOrder(attendee(t)), attendee(t, "jordan@example.com", "Info Requested", `"501"`, `"504"`),
		attendee(t, `"cancelled": false`, `"cancelled": true`),
		attendee(t, "2026-12-21T10:00:00Z", "2026-12-22T00:00:00Z", "jordan@example.com", "late@example.com"),
	}, ",") + `],"pagination":{"has_more_items":true,"continuation":"NEXT"}}`
	for _, kind := range []string{"embedded", "remote"} {
		s := newService()
		s.replies["GET /organizations/100/attendees/"] = []reply{{200, first}, {200, noAttendees}}
		executor := s.executors(t)[kind]
		window := &v1.ImportReadWindow{UpdatedFrom: "2026-12-21T10:00:00Z", UpdatedUntil: "2026-12-22T00:00:00Z"}
		page := read(t, executor, importRequest("attendees", "all", nil, window))
		operations := page.GetOperations()
		if page.GetComplete() || len(operations) != 2 {
			t.Fatalf("%s: %v", kind, page)
		}
		if got := operations[0].GetCustomer(); got.GetEmail() != "jordan@example.com" || got.GetFirstName() != "Jordan" ||
			got.GetExternalId() == "" || got.GetEmailSubscription() != nil {
			t.Errorf("%s: %v", kind, got)
		}
		if operations[1].GetSkipped().GetExternalId() != "504" {
			t.Errorf("%s: %v", kind, operations[1])
		}
		if last := read(t, executor, importRequest("attendees", "all", page.GetCheckpoint(), window)); !last.GetComplete() {
			t.Errorf("%s: %v", kind, last)
		}
		queries := s.queries["GET /organizations/100/attendees/"]
		if !strings.Contains(queries[0], "changed_since=2026-12-21T10%3A00%3A00Z") || !strings.Contains(queries[1], "continuation=NEXT") {
			t.Errorf("%s: %v", kind, queries)
		}

		used := withOrder(attendee(t, `"unused"`, `"used"`))
		s.replies["GET /organizations/100/attendees/"] = []reply{{200, `{"attendees":[` + used + "," + withOrder(guest(t)) + `],"pagination":{}}`}}
		history := read(t, executor, importRequest("tickets", "backfill", nil, &v1.ImportReadWindow{OccurredBefore: "2026-12-25T00:00:00Z"}))
		var actions []string
		for _, operation := range history.GetOperations() {
			actions = append(actions, operation.GetEvent().GetTrack().GetAction())
		}
		if !history.GetComplete() || !slices.Equal(actions, []string{"Ticket Purchased", "Event Attended"}) {
			t.Errorf("%s: %v", kind, history)
		}
		bounded := importRequest("tickets", "backfill", nil, &v1.ImportReadWindow{OccurredBefore: "2026-12-20T10:00:00Z"})
		if none := read(t, executor, bounded); len(none.GetOperations()) != 0 {
			t.Errorf("%s: the end is not exclusive: %v", kind, none)
		}
		other := importRequest("attendees", "all", nil, nil)
		other.Account.Id = "200"
		if got := read(t, executor, other); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func check(t *testing.T, executor integrations.Executor, values map[string]string, bound string) *v1.CheckConnectionResponse {
	t.Helper()
	response, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: eventbrite.ID, SettingsVersion: 1, Id: bound, Access: integrations.ByCredentials(values)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestOrganizations(t *testing.T) {
	s := newService()
	two := []reply{
		{200, `{"organizations":[{"id":"100"}],"pagination":{"has_more_items":true,"continuation":"NEXT"}}`},
		{200, `{"organizations":[{"id":"200"}],"pagination":{"has_more_items":false}}`},
	}
	for kind, executor := range s.executors(t) {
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
			s.replies["GET /users/me/organizations/"] = slices.Clone(two)
			s.replies["GET /organizations/200/webhooks/"] = []reply{{200, noHooks}}
			got := check(t, executor, map[string]string{"privateToken": token, "organizationId": one.entered}, one.bound)
			if got.GetIssue().GetKind() != one.issue || got.GetAccountId() != one.account {
				t.Errorf("%s %s: %v", kind, name, got)
			}
		}
	}
}

func TestARefusedRequest(t *testing.T) {
	s := newService()
	s.replies["GET /users/me/organizations/"] = []reply{{404, `<p>jordan@example.com ` + token}}
	for kind, executor := range s.executors(t) {
		got := check(t, executor, credentials, "")
		if got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED ||
			got.GetAccess() != v1.CheckState_CHECK_STATE_UNKNOWN || strings.Contains(got.String(), token) {
			t.Errorf("%s: %v", kind, got)
		}
		if got := read(t, executor, importRequest("attendees", "all", nil, nil)); got.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED {
			t.Errorf("%s: import %v", kind, got)
		}
	}
}

func TestSubscription(t *testing.T) {
	const actions = `["order.placed","order.refunded","order.updated","attendee.updated","barcode.checked_in"]`
	for _, kind := range []string{"embedded", "remote"} {
		s := newService()
		executor := s.executors(t)[kind]
		set := func(active bool, url string, settings map[string]string) *v1.TopicSubscriptionResponse {
			response, err := executor.SetTopicSubscription(t.Context(), &v1.TopicSubscriptionRequest{
				Account: &v1.Account{ProviderId: eventbrite.ID, SettingsVersion: 1, Id: account, Access: integrations.ByCredentials(credentials)}, TopicId: "tickets", Url: url,
				Active: active, VerificationSettings: settings,
			})
			if err != nil {
				t.Fatal(err)
			}
			return response
		}
		made := set(true, address+"?a=b", map[string]string{"webhookToken": secret})
		if made.GetIssue().GetKind() != 0 || len(made.GetVerificationSettings()) != 0 || !strings.Contains(s.bodies[0], `?a=b\u0026token=`+secret) {
			t.Errorf("%s: %v %v", kind, made, s.bodies)
		}
		hooks := `{"webhooks":[{"id":"1","endpoint_url":"` + address + `?token=` + secret + `","actions":` + actions + `},` +
			`{"id":"2","endpoint_url":"` + address + `?token=old","actions":` + actions + `},` +
			`{"id":"3","endpoint_url":"https://other.example.com/?token=x","actions":[]}],"pagination":{}}`
		s.replies["GET /organizations/100/webhooks/"] = []reply{{200, hooks}}
		s.replies["DELETE /webhooks/2/"] = []reply{{200, `{"success":true}`}}
		s.sent = nil
		again := set(true, address, map[string]string{"webhookToken": secret})
		if len(again.GetVerificationSettings()) != 0 ||
			!slices.Equal(s.sent, []string{"GET /users/me/organizations/", "GET /organizations/100/webhooks/", "DELETE /webhooks/2/"}) {
			t.Errorf("%s: %v %v", kind, again, s.sent)
		}
		s.sent = nil
		if got := set(false, address, nil); got.GetIssue().GetKind() != 0 || !slices.Contains(s.sent, "DELETE /webhooks/1/") ||
			slices.Contains(s.sent, "DELETE /webhooks/3/") || slices.Contains(s.sent, "POST /organizations/100/webhooks/") {
			t.Errorf("%s: %v %v", kind, got, s.sent)
		}
	}
}

func TestSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(eventbrite.New(&http.Client{Transport: newService()})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, eventbrite.ID, func(t *testing.T, executor integrations.Executor, _ uint32, example integrationstest.SettingsExample) {
		if got := check(t, executor, example.Account, ""); got.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
			t.Errorf("response %v", got)
		}
	})
}

func TestImportOfAPageWithoutItsList(t *testing.T) {
	s := newService()
	for kind, executor := range s.executors(t) {
		s.replies["GET /organizations/100/attendees/"] = []reply{{200, `{"pagination":{"has_more_items":false}}`}}
		missing := read(t, executor, importRequest("attendees", "all", nil, nil))
		if missing.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || missing.GetComplete() {
			t.Errorf("%s: a missing list: %v", kind, missing)
		}
		s.replies["GET /organizations/100/attendees/"] = []reply{{200, noAttendees}}
		if got := read(t, executor, importRequest("attendees", "all", nil, nil)); got.GetIssue() != nil || !got.GetComplete() {
			t.Errorf("%s: an empty list: %v", kind, got)
		}
	}
}
