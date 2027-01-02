package bitrix24_test

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/bitrix24"
)

const (
	code             = "examplecode12345"
	applicationToken = "an-application-token-of-32-chars"
	host             = "example.bitrix24.com"
)

var credentials = map[string]string{"webhookUrl": "https://example.bitrix24.com/rest/1/" + code + "/"}

type reply struct {
	status int
	body   string
}

func result(value string) reply { return reply{200, `{"result":` + value + `,"time":{}}`} }

// portal answers the methods of one account and keeps what it was sent.
type portal struct {
	replies map[string]reply
	sent    []string
	bodies  map[string]string
	down    bool
}

func (p *portal) RoundTrip(req *http.Request) (*http.Response, error) {
	method, found := strings.CutPrefix(req.URL.Path, "/rest/1/"+code+"/")
	if req.URL.Host != host || !found || req.Method != http.MethodPost {
		return nil, fmt.Errorf("unexpected request")
	}
	if p.down {
		return nil, errors.New("connection reset")
	}
	method = strings.TrimSuffix(method, ".json")
	body, _ := io.ReadAll(req.Body)
	p.sent = append(p.sent, method)
	if p.bodies == nil {
		p.bodies = map[string]string{}
	}
	p.bodies[method] = string(body)
	answer, known := p.replies[method]
	if !known {
		answer = reply{404, `{"error":"ERROR_METHOD_NOT_FOUND","error_description":"Method not found!"}`}
	}
	return &http.Response{StatusCode: answer.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer.body)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, replies map[string]reply, run func(t *testing.T, executor integrations.Executor, p *portal)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			p := &portal{replies: replies}
			registry := executor.NewRegistry()
			if err := registry.Register(bitrix24.New(&http.Client{Transport: p})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, p)
		})
	}
}

func check(t *testing.T, executor integrations.Executor, account map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Access: integrations.ByCredentials(account)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestConnectionCheck(t *testing.T) {
	refused := func(status int, code, description string) reply {
		return reply{status, fmt.Sprintf(`{"error":%q,"error_description":%q}`, code, description)}
	}
	for name, test := range map[string]struct {
		reply reply
		issue v1.IssueKind
	}{
		"connected":       {result(`[]`), v1.IssueKind_ISSUE_KIND_UNSPECIFIED},
		"a wrong code":    {refused(401, "INVALID_CREDENTIALS", "Invalid request credentials"), v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"without crm":     {refused(401, "insufficient_scope", "higher privileges"), v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"without rights":  {refused(400, "", "Access denied."), v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"without the API": {refused(401, "ACCESS_DENIED", "REST is available only by subscription"), v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"overloaded":      {refused(401, "OVERLOAD_LIMIT", "REST API is blocked due to overload"), v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"moved":           {reply{301, ``}, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"too fast":        {refused(503, "QUERY_LIMIT_EXCEEDED", "Too many requests"), v1.IssueKind_ISSUE_KIND_THROTTLED},
		"blocked method":  {refused(429, "OPERATION_TIME_LIMIT", "blocked"), v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"crm.contact.list": test.reply}, func(t *testing.T, executor integrations.Executor, _ *portal) {
				report := check(t, executor, credentials)
				if report.GetIssue().GetKind() != test.issue || (test.issue == 0 && report.GetAccountId() != host) {
					t.Errorf("report = %v", report)
				}
			})
		})
	}
}

func TestTheCheckSaysWhetherWonDealsCanBeTold(t *testing.T) {
	for name, test := range map[string]struct {
		history reply
		state   v1.CheckState
	}{
		"told":     {stages(), v1.CheckState_CHECK_STATE_AVAILABLE},
		"refused":  {reply{400, `{"error":"","error_description":"Access denied."}`}, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		"too fast": {reply{503, `{"error":"QUERY_LIMIT_EXCEEDED"}`}, v1.CheckState_CHECK_STATE_UNKNOWN},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{"crm.contact.list": result(`[]`), "crm.stagehistory.list": test.history}, func(t *testing.T, executor integrations.Executor, _ *portal) {
				report := check(t, executor, credentials)
				if report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || len(report.GetPermissions()) != 1 ||
					report.GetPermissions()[0].GetPermission() != v1.Permission_PERMISSION_WON_DEALS_READ ||
					report.GetPermissions()[0].GetAvailability() != test.state {
					t.Errorf("report = %v", report)
				}
			})
		})
	}
}

func TestTheHostOfAWebhookIsReadInAnyCase(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, p *portal) {
		check(t, executor, map[string]string{"webhookUrl": " HTTPS://Example.Bitrix24.com/rest/1/" + code + " "})
		if len(p.sent) == 0 {
			t.Error("the webhook is not called")
		}
	})
}

func TestOnlyACloudWebhookIsCalled(t *testing.T) {
	for _, address := range []string{
		"", "http://example.bitrix24.com/rest/1/" + code + "/", "https://example.com/rest/1/" + code + "/",
		"https://example.bitrix24.com.example.com/rest/1/" + code + "/", "https://example.bitrix24.com@example.com/rest/1/" + code + "/",
		"https://example.bitrix24.com:8443/rest/1/" + code + "/", "https://example.bitrix24.com/rest/1/" + code + "/profile.json",
		"https://example.bitrix24.com/rest/1/" + code + "?x=1",
	} {
		each(t, nil, func(t *testing.T, executor integrations.Executor, p *portal) {
			report := check(t, executor, map[string]string{"webhookUrl": address})
			if report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || len(p.sent) != 0 {
				t.Errorf("%q: %v, sent %v", address, report, p.sent)
			}
		})
	}
}

func TestATransportErrorKeepsTheSecret(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(bitrix24.New(&http.Client{Transport: &portal{down: true}})); err != nil {
		t.Fatal(err)
	}
	report, err := registry.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Access: integrations.ByCredentials(credentials)},
	})
	if strings.Contains(fmt.Sprint(report, err), code) || report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
		t.Errorf("report = %v, %v", report, err)
	}
}

func read(t *testing.T, executor integrations.Executor, account, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, StreamId: "contacts", SyncMode: "all",
		Checkpoint: []byte(checkpoint), Window: window,
	})
	if err != nil {
		t.Fatal(err)
	}
	return page
}

const contactFields = `{"ID":{"type":"integer"},
	"UF_CRM_1689930044129":{"type":"enumeration","listLabel":"Lead source","items":[{"ID":"3211","VALUE":"Fair"},{"ID":"3213","VALUE":"Site"}]},
	"UF_CRM_1689930055555":{"type":"boolean","listLabel":"VIP"},
	"UF_CRM_1689930066666":{"type":"double","listLabel":"Бюджет"},
	"UF_CRM_1689930077777":{"type":"file","listLabel":"Scan"}}`

func TestContactsAreReadWithTheirFields(t *testing.T) {
	each(t, map[string]reply{
		"crm.contact.fields": result(contactFields),
		"crm.contact.list": result(`[{"ID":"7","NAME":"Ada","LAST_NAME":"Lovelace","ASSIGNED_BY_ID":"3","SOURCE_ID":"WEB","TYPE_ID":null,
			"EMAIL":[{"VALUE":"ada@example.com","VALUE_TYPE":"WORK"},{"VALUE":"two@example.com"}],
			"PHONE":[{"VALUE":"ext. 12"},{"VALUE":"+44 20 7946 0958"}],
			"UF_CRM_1689930044129":["3211","3213"],"UF_CRM_1689930055555":"1","UF_CRM_1689930066666":1200.5,"UF_CRM_1689930077777":{"id":4}},
			{"ID":"9","NAME":"Grace","PHONE":[{"VALUE":"8 (900) 000-00-00"}],"UF_CRM_1689930044129":false}]`),
	}, func(t *testing.T, executor integrations.Executor, p *portal) {
		page := read(t, executor, host, "", nil)
		if !page.GetComplete() || len(page.GetCheckpoint()) != 0 || len(page.GetOperations()) != 2 {
			t.Fatalf("page = %v", page)
		}
		person := page.GetOperations()[0].GetCustomer()
		if person.GetExternalId() != "7" || person.GetEmail() != "ada@example.com" || person.GetPhone() != "+442079460958" ||
			person.GetFirstName() != "Ada" || person.GetLastName() != "Lovelace" || person.GetEmailSubscription() != nil {
			t.Errorf("person = %v", person)
		}
		got := map[string]any{}
		for name, value := range person.GetProperties() {
			got[name] = value.AsInterface()
		}
		if phone := page.GetOperations()[1].GetCustomer().GetPhone(); phone != "+79000000000" {
			t.Errorf("phone typed without its plus = %q", phone)
		}
		if empty := page.GetOperations()[1].GetCustomer().GetProperties(); len(empty) != 0 {
			t.Errorf("empty fields gave %v", empty)
		}
		want := map[string]any{"custom.owner_id": "3", "custom.source": "WEB", "custom.lead_source_044129": "Fair, Site",
			"custom.vip_055555": true, "custom.field_066666": 1200.5}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("properties = %v, want %v", got, want)
		}
		if body := p.bodies["crm.contact.list"]; !strings.Contains(body, `"start":-1`) || !strings.Contains(body, `"\u003eID":0`) || strings.Contains(body, "DATE_MODIFY") {
			t.Errorf("body = %s", body)
		}
	})
}

func TestAFullPageGoesOnFromItsLastContact(t *testing.T) {
	rows := make([]string, 50)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"ID":"%d"}`, i+101)
	}
	each(t, map[string]reply{
		"crm.contact.fields": result(`{}`), "crm.contact.list": result("[" + strings.Join(rows, ",") + "]"),
	}, func(t *testing.T, executor integrations.Executor, p *portal) {
		window := &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"}
		page := read(t, executor, host, "100", window)
		if page.GetComplete() || string(page.GetCheckpoint()) != "150" || len(page.GetOperations()) != 50 {
			t.Fatalf("page = %v", page.GetCheckpoint())
		}
		var sent struct{ Filter map[string]any }
		_ = json.Unmarshal([]byte(p.bodies["crm.contact.list"]), &sent)
		if fmt.Sprint(sent.Filter) != "map[<DATE_MODIFY:2026-12-01T11:00:01+00:00 >=DATE_MODIFY:2026-12-01T10:00:00+00:00 >ID:100]" {
			t.Errorf("filter = %v", sent.Filter)
		}
		// A list that does not move past the checkpoint is not read again.
		if _, err := executor.ReadImportPage(t.Context(), &v1.ReadImportPageRequest{
			Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: 1, Id: host, Access: integrations.ByCredentials(credentials)}, StreamId: "contacts", SyncMode: "all",
			Checkpoint: []byte("500"),
		}); err == nil {
			t.Error("a list behind the checkpoint was accepted")
		}
	})
}

func TestAnImportIsRefused(t *testing.T) {
	each(t, map[string]reply{"crm.contact.list": {503, `{"error":"QUERY_LIMIT_EXCEEDED","error_description":"Too many requests"}`}},
		func(t *testing.T, executor integrations.Executor, p *portal) {
			if issue := read(t, executor, host, "", nil).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_THROTTLED {
				t.Errorf("issue = %v", issue)
			}
			if issue := read(t, executor, "other.bitrix24.com", "", nil).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS {
				t.Errorf("another account: %v", issue)
			}
			if issue := read(t, executor, host, "x", nil).GetIssue().GetKind(); issue != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
				t.Errorf("a wrong checkpoint: %v", issue)
			}
		})
}

// eventTime is 2026-12-01T10:00:00Z.
const eventTime = "1796119200"

func event(name, token, id string) string {
	return url.Values{"event": {name}, "data[FIELDS][ID]": {id}, "ts": {eventTime}, "auth[application_token]": {token}, "auth[domain]": {host}}.Encode()
}

func callback(secret, body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook",
		Body: []byte(body), Settings: map[string]string{"applicationToken": secret},
		Headers: []*v1.CallbackHeader{{Name: "Content-Type", Values: [][]byte{[]byte("application/x-www-form-urlencoded")}}},
	}
}

func deliver(t *testing.T, executor integrations.Executor, secret, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), callback(secret, body))
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestADeliveryIsCheckedByItsToken(t *testing.T) {
	verified, unauthentic := v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
	for name, test := range map[string]struct {
		secret, body string
		outcome      v1.CallbackOutcome
		kind         string
	}{
		"added":         {applicationToken, event("ONCRMDEALADD", applicationToken, "12"), verified, "created"},
		"edited":        {applicationToken, event("ONCRMDEALUPDATE", applicationToken, "12"), verified, "updated"},
		"from an app":   {applicationToken, event("ONCRMDEALMOVETOCATEGORY", applicationToken, "12"), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, ""},
		"deleted":       {applicationToken, event("ONCRMDEALDELETE", applicationToken, "12"), v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED, ""},
		"a wrong token": {applicationToken, event("ONCRMDEALADD", "guess", "12"), unauthentic, ""},
		"no token set":  {"", event("ONCRMDEALADD", "", "12"), unauthentic, ""},
		"not a form":    {applicationToken, `%zz`, unauthentic, ""},
		"not an id":     {applicationToken, event("ONCRMDEALADD", applicationToken, "x"), v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, p *portal) {
				response := deliver(t, executor, test.secret, test.body)
				references := response.GetBusinessEvents().GetNotificationReferences()
				if response.GetOutcome() != test.outcome || (test.kind == "") != (len(references) == 0) {
					t.Fatalf("response = %v", response)
				}
				if test.kind != "" && (references[0].GetKind() != test.kind || references[0].GetId() != "12" || len(p.sent) != 0) {
					t.Errorf("reference = %v", references[0])
				}
			})
		})
	}
}

func resolve(t *testing.T, executor integrations.Executor, name string) *v1.ResolveNotificationResponse {
	t.Helper()
	reference := deliver(t, executor, applicationToken, event(name, applicationToken, "12")).GetBusinessEvents().GetNotificationReferences()[0]
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Id: host, Access: integrations.ByCredentials(credentials)}, Reference: reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func dealRecord(semantics, moved, person string) reply {
	return result(fmt.Sprintf(`{"ID":"12","TITLE":"Secret plan","CONTACT_ID":%q,"STAGE_ID":"C2:WON","CATEGORY_ID":"2",
		"STAGE_SEMANTIC_ID":%q,"OPPORTUNITY":"300.50","CURRENCY_ID":"EUR","DATE_CREATE":"2026-11-01T10:00:00+00:00","MOVED_TIME":%q}`,
		person, semantics, moved))
}

const justMoved = "2026-12-01T12:59:58+03:00"

func account(deal reply) map[string]reply {
	return map[string]reply{
		"crm.deal.get":     deal,
		"crm.contact.get":  result(`{"ID":"7","NAME":"Ada","EMAIL":[{"VALUE":"ada@example.com"}]}`),
		"crm.status.list":  result(`[{"NAME":"Contract"}]`),
		"crm.category.get": result(`{"category":{"name":"Sales"}}`),
	}
}

func TestADealEventIsAboutItsContact(t *testing.T) {
	for name, test := range map[string]struct{ semantics, moved, event, action string }{
		"added":       {"P", "2026-11-01T10:00:00+00:00", "ONCRMDEALADD", "Deal Created"},
		"added a won": {"S", "2026-11-01T10:00:00+00:00", "ONCRMDEALADD", "Deal Created"},
		"stage":       {"P", justMoved, "ONCRMDEALUPDATE", "Deal Stage Changed"},
		"won":         {"S", justMoved, "ONCRMDEALUPDATE", "Deal Won"},
		"lost":        {"F", justMoved, "ONCRMDEALUPDATE", "Deal Lost"},
		"never moved": {"P", "2026-11-01T10:00:00+00:00", "ONCRMDEALUPDATE", ""},
		"moved long":  {"S", "2026-11-20T10:00:00+00:00", "ONCRMDEALUPDATE", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, account(dealRecord(test.semantics, test.moved, "7")), func(t *testing.T, executor integrations.Executor, p *portal) {
				items := resolve(t, executor, test.event).GetOperations().GetItems()
				if test.action == "" {
					if len(items) != 1 || items[0].GetIgnore() == nil {
						t.Fatalf("items = %v", items)
					}
					return
				}
				if len(items) != 2 || items[0].GetUserId() != "" || items[1].GetTrack().GetAction() != test.action {
					t.Fatalf("items = %v", items)
				}
				var traits, properties map[string]any
				_ = json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits)
				_ = json.Unmarshal(items[1].GetTrack().GetPropertiesJson(), &properties)
				if fmt.Sprint(traits) != "map[email:ada@example.com firstName:Ada]" ||
					fmt.Sprint(properties) != "map[currency:EUR dealId:12 pipeline:Sales stage:Contract value:300.5]" {
					t.Errorf("traits %v, properties %v", traits, properties)
				}
				if body := p.bodies["crm.status.list"]; !strings.Contains(body, `"ENTITY_ID":"DEAL_STAGE_2"`) {
					t.Errorf("stages of %s", body)
				}
			})
		})
	}
}

func TestADealThatCannotBeRead(t *testing.T) {
	missing := reply{400, `{"error":"","error_description":"Not found"}`}
	denied := reply{400, `{"error":"","error_description":"Access denied."}`}
	for name, test := range map[string]struct {
		replies map[string]reply
		check   func(*v1.ResolveNotificationResponse) bool
	}{
		"gone": {account(missing), func(r *v1.ResolveNotificationResponse) bool {
			return r.GetIgnored() == v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND
		}},
		"out of sight": {account(denied), func(r *v1.ResolveNotificationResponse) bool {
			return r.GetIgnored() == v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED
		}},
		"too fast": {account(reply{503, `{"error":"QUERY_LIMIT_EXCEEDED"}`}), func(r *v1.ResolveNotificationResponse) bool {
			return r.GetIssue().GetKind() == v1.IssueKind_ISSUE_KIND_THROTTLED && r.GetResult() == nil
		}},
		"no contact": {account(dealRecord("S", justMoved, "0")), func(r *v1.ResolveNotificationResponse) bool {
			return r.GetOperations().GetItems()[0].GetIgnore() != nil
		}},
		"no email": {map[string]reply{"crm.deal.get": dealRecord("S", justMoved, "7"), "crm.contact.get": result(`{"ID":"7"}`)},
			func(r *v1.ResolveNotificationResponse) bool {
				return r.GetOperations().GetItems()[0].GetIgnore() != nil
			}},
		"names fail": {map[string]reply{"crm.deal.get": dealRecord("S", justMoved, "7"),
			"crm.contact.get": result(`{"ID":"7","EMAIL":[{"VALUE":"ada@example.com"}]}`), "crm.status.list": {500, ``}},
			func(r *v1.ResolveNotificationResponse) bool {
				return r.GetIssue().GetKind() == v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
			}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.replies, func(t *testing.T, executor integrations.Executor, _ *portal) {
				if response := resolve(t, executor, "ONCRMDEALUPDATE"); !test.check(response) {
					t.Errorf("response = %v", response)
				}
			})
		})
	}
}

// resolveAt resolves an edit of the deal whose event left the queue at the given time.
func resolveAt(t *testing.T, executor integrations.Executor, at time.Time) []*v1.EventSourceResult {
	t.Helper()
	body := strings.Replace(event("ONCRMDEALUPDATE", applicationToken, "12"), eventTime, strconv.FormatInt(at.Unix(), 10), 1)
	reference := deliver(t, executor, applicationToken, body).GetBusinessEvents().GetNotificationReferences()[0]
	response, err := executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Id: host, Access: integrations.ByCredentials(credentials)}, Reference: reference,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetOperations().GetItems()
}

// The app knows a delivery by its reference, so a later edit must not find the move again.
func TestOneMoveIsNotRecordedByLaterEdits(t *testing.T) {
	moved, err := time.Parse(time.RFC3339, justMoved)
	if err != nil {
		t.Fatal(err)
	}
	each(t, account(dealRecord("S", justMoved, "7")), func(t *testing.T, executor integrations.Executor, _ *portal) {
		for after, events := range map[time.Duration]int{
			-time.Minute: 0, -time.Second: 0, 0: 2, 2 * time.Second: 2, 10 * time.Second: 2,
			11 * time.Second: 0, 30 * time.Second: 0, 30 * time.Minute: 0,
		} {
			items := resolveAt(t, executor, moved.Add(after))
			if recorded := len(items) == 2; recorded != (events == 2) {
				t.Errorf("%v after the move: %v", after, items)
			}
		}
	})
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	p := &portal{replies: map[string]reply{"crm.contact.list": result(`[]`)}}
	if err := registry.Register(bitrix24.New(&http.Client{Transport: p})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, bitrix24.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != host {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAPageWithoutItsList(t *testing.T) {
	each(t, map[string]reply{"crm.contact.list": {200, `{"time":{}}`}}, func(t *testing.T, executor integrations.Executor, _ *portal) {
		page := read(t, executor, host, "", nil)
		if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || page.GetComplete() {
			t.Errorf("page = %v", page)
		}
	})
	each(t, map[string]reply{"crm.contact.list": result(`[]`)}, func(t *testing.T, executor integrations.Executor, _ *portal) {
		if page := read(t, executor, host, "", nil); page.GetIssue() != nil || !page.GetComplete() {
			t.Errorf("an empty list: %v", page)
		}
	})
}

// stages is the answer with the history of a deal, the latest stage first.
func stages(records ...string) reply {
	return result(`{"items":[` + strings.Join(records, ",") + `]}`)
}

func stageRecord(semantic string, at time.Time) string {
	return fmt.Sprintf(`{"ID":1,"OWNER_ID":12,"STAGE_SEMANTIC_ID":%q,"CREATED_TIME":%q}`, semantic, at.Format(time.RFC3339))
}

func TestWonDeals(t *testing.T) {
	integrationstest.WonDeals(t, integrationstest.DealCRM{}, func(_ *testing.T, history integrationstest.DealHistory) integrationstest.DealReport {
		records := []string{stageRecord("P", history.Moves[0].At.AddDate(0, 0, -1))}
		var semantic string
		moves := slices.Concat(history.Moves, history.Later)
		for _, move := range moves {
			semantic = "P"
			if move.Won {
				semantic = "S"
			}
			records = append([]string{stageRecord(semantic, move.At)}, records...)
		}
		told, last, contact := history.Moves[len(history.Moves)-1].At.Add(time.Second), moves[len(moves)-1], "7"
		if history.Edited {
			told = told.Add(time.Hour)
		}
		category := 2
		if last.Elsewhere {
			category = 3
		}
		amount := cmp.Or(history.Amount, "0")
		if !strings.Contains(amount, ".") {
			amount += ".00"
		}
		if history.Nobody {
			contact = "0"
		}
		replies := account(result(fmt.Sprintf(`{"ID":"12","CONTACT_ID":%q,"STAGE_ID":"C%d:X","CATEGORY_ID":"%d","STAGE_SEMANTIC_ID":%q,"OPPORTUNITY":%q,
			"CURRENCY_ID":%q,"DATE_CREATE":"2026-11-01T10:00:00+00:00","MOVED_TIME":%q}`,
			contact, category, category, semantic, amount, history.Currency, last.At.Format(time.RFC3339))))
		replies["crm.stagehistory.list"] = stages(records...)
		body := strings.Replace(event("ONCRMDEALUPDATE", applicationToken, "12"), eventTime, strconv.FormatInt(told.Unix(), 10), 1)
		return integrationstest.DealReport{
			Provider: bitrix24.New(&http.Client{Transport: &portal{replies: replies}}),
			Callback: callback(applicationToken, body),
			Resolve: &v1.ResolveNotificationRequest{
				Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Id: host, Access: integrations.ByCredentials(credentials)},
			},
		}
	})
}

func TestWhatADealEventSaysOfWinning(t *testing.T) {
	moved, err := time.Parse(time.RFC3339, justMoved)
	if err != nil {
		t.Fatal(err)
	}
	created, added := "2026-11-01T10:00:00+00:00", time.Date(2026, time.November, 1, 10, 0, 0, 0, time.UTC)
	earlier := moved.Add(-time.Hour)
	unread := reply{400, `{"error":"","error_description":"Access denied."}`}
	for name, test := range map[string]struct {
		semantic, moved, event string
		history                reply
		action                 string
		won                    bool
		left                   time.Time
	}{
		"added as won":            {"S", created, "ONCRMDEALADD", unread, "Deal Created", true, time.Time{}},
		"added, won before read":  {"S", justMoved, "ONCRMDEALADD", unread, "Deal Created", false, time.Time{}},
		"added as won, moved on":  {"S", justMoved, "ONCRMDEALADD", stages(stageRecord("S", moved), stageRecord("S", added)), "Deal Created", true, time.Time{}},
		"added open, then won":    {"S", justMoved, "ONCRMDEALADD", stages(stageRecord("S", moved), stageRecord("P", added)), "Deal Created", false, time.Time{}},
		"won since it was added":  {"S", justMoved, "ONCRMDEALUPDATE", stages(stageRecord("S", moved), stageRecord("S", added)), "Deal Stage Changed", false, time.Time{}},
		"lost":                    {"F", justMoved, "ONCRMDEALUPDATE", stages(stageRecord("F", moved), stageRecord("S", earlier)), "Deal Lost", false, moved},
		"moved on since it left":  {"P", justMoved, "ONCRMDEALUPDATE", stages(stageRecord("P", moved), stageRecord("P", earlier), stageRecord("S", earlier.Add(-time.Hour))), "Deal Stage Changed", false, earlier},
		"won in another pipeline": {"S", justMoved, "ONCRMDEALUPDATE", stages(stageRecord("S", moved), stageRecord("S", earlier), stageRecord("P", earlier.Add(-time.Hour))), "Deal Stage Changed", false, time.Time{}},
		"two records of one win":  {"S", justMoved, "ONCRMDEALUPDATE", stages(stageRecord("S", moved), stageRecord("S", moved), stageRecord("P", earlier)), "Deal Won", true, time.Time{}},
		"won, history unread":     {"S", justMoved, "ONCRMDEALUPDATE", unread, "Deal Won", false, time.Time{}},
		"moved, history unread":   {"P", justMoved, "ONCRMDEALUPDATE", unread, "Deal Stage Changed", false, time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			replies := account(dealRecord(test.semantic, test.moved, "7"))
			replies["crm.stagehistory.list"] = test.history
			each(t, replies, func(t *testing.T, executor integrations.Executor, _ *portal) {
				items := resolve(t, executor, test.event).GetOperations().GetItems()
				if len(items) != 2 {
					t.Fatalf("items = %v", items)
				}
				track := items[1].GetTrack()
				if track.GetAction() != test.action || (track.GetDealWon() != nil) != test.won || (track.GetDealLeftWon() != nil) == test.left.IsZero() ||
					(!test.left.IsZero() && !track.GetDealLeftWon().GetLeftAt().AsTime().Equal(test.left)) {
					t.Errorf("track = %v", track)
				}
			})
		})
	}
}

func TestADealEventWaitsForItsHistory(t *testing.T) {
	at := time.Date(2026, time.December, 1, 9, 59, 58, 0, time.UTC)
	for name, test := range map[string]struct {
		semantic string
		history  reply
		issue    v1.IssueKind
	}{
		"moved, too fast":    {"P", reply{503, `{"error":"QUERY_LIMIT_EXCEEDED"}`}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"won, too fast":      {"S", reply{503, `{"error":"QUERY_LIMIT_EXCEEDED"}`}, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"won, down":          {"S", reply{500, ``}, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"won, not there":     {"S", stages(stageRecord("P", at.Add(-time.Hour))), v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"won, nothing yet":   {"S", stages(), v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"moved, nothing yet": {"P", stages(), v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"left, not there":    {"P", stages(stageRecord("S", at.Add(-time.Hour))), v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			replies := account(dealRecord(test.semantic, justMoved, "7"))
			replies["crm.stagehistory.list"] = test.history
			each(t, replies, func(t *testing.T, executor integrations.Executor, _ *portal) {
				if response := resolve(t, executor, "ONCRMDEALUPDATE"); response.GetIssue().GetKind() != test.issue || response.GetResult() != nil {
					t.Errorf("response = %v", response)
				}
			})
		})
	}
}

// A deal is won and an hour later moved to the won stage of another pipeline, while Bitrix24 tells the history or not.
func TestARefusedHistoryMakesNoWinningOfItsOwn(t *testing.T) {
	won := time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC)
	moved := won.Add(time.Hour)
	refused := reply{400, `{"error":"","error_description":"Access denied."}`}
	atFirst := stages(stageRecord("S", won), stageRecord("P", won.Add(-time.Hour)))
	atLast := stages(stageRecord("S", moved), stageRecord("S", won), stageRecord("P", won.Add(-time.Hour)))
	each(t, nil, func(t *testing.T, executor integrations.Executor, p *portal) {
		winnings := map[string]int{}
		for _, step := range []struct {
			event, last time.Time
			history     reply
			wins        bool
		}{
			{won, won, refused, false}, {won, won, atFirst, true},
			{won, moved, refused, false}, {won, moved, atLast, true},
			{moved, moved, refused, false}, {moved, moved, atLast, false},
		} {
			replies := account(dealRecord("S", step.last.Format(time.RFC3339), "7"))
			replies["crm.stagehistory.list"] = step.history
			p.replies = replies
			wins := false
			for _, item := range resolveAt(t, executor, step.event.Add(time.Second)) {
				if deal := item.GetTrack().GetDealWon(); deal != nil {
					wins = true
					winnings[item.GetMessageId()+" "+deal.GetWonAt().AsTime().String()]++
				}
			}
			if wins != step.wins {
				t.Errorf("%+v tells of a winning: %v", step, wins)
			}
		}
		if len(winnings) != 1 {
			t.Errorf("winnings = %v, want one", winnings)
		}
	})
}
