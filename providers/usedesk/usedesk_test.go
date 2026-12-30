package usedesk_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/usedesk"
)

const (
	apiToken      = "0123456789abcdef0123456789abcdef01234567"
	applicationID = "0e8f678d8327eb3292a28c8165957b282a1b2f8b"
	company       = "153561"
)

var credentials = map[string]string{"apiToken": apiToken}

func refused(code int) string { return fmt.Sprintf(`{"code":%d,"error":"refused"}`, code) }

// desk answers the methods of one account and keeps the forms it was sent.
type desk struct {
	replies map[string]string
	forms   map[string]url.Values
	down    bool
}

func (d *desk) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.usedesk.ru" || req.URL.RawQuery != "" || req.Method != http.MethodPost {
		return nil, fmt.Errorf("unexpected request")
	}
	if d.down {
		return nil, errors.New("connection reset")
	}
	method := strings.TrimPrefix(req.URL.Path, "/")
	body, _ := io.ReadAll(req.Body)
	form, _ := url.ParseQuery(string(body))
	if d.forms == nil {
		d.forms = map[string]url.Values{}
	}
	d.forms[method] = form
	answer, known := d.replies[method]
	switch {
	case form.Get("api_token") != apiToken:
		answer = refused(112)
	case !known:
		answer = refused(111)
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, replies map[string]string, run func(t *testing.T, executor integrations.Executor, d *desk)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			d := &desk{replies: replies}
			registry := executor.NewRegistry()
			if err := registry.Register(usedesk.New(&http.Client{Transport: d})); err != nil {
				t.Fatal(err)
			}
			var executor integrations.Executor = registry
			if mode == "grpc" {
				executor = integrationstest.Remote(t, registry)
			}
			run(t, executor, d)
		})
	}
}

const (
	listed = `[{"id":2,"name":"Ada Lovelace","emails":"ada@example.com","phone":null,"tickets":[12]}]`
	ada    = `[{"client":{"id":2,"name":"Ada Lovelace","note":"a private note","company_id":153561,"spammer":0,
		"emails":[{"email":""},{"email":"ada@example.com"}],"phones":[{"phone":"79254697403","type":"home"}]}}]`
)

func TestConnectionCheck(t *testing.T) {
	for name, test := range map[string]struct {
		replies map[string]string
		access  v1.CheckState
		issue   v1.IssueKind
	}{
		"by a client":     {map[string]string{"clients": listed, "client": ada}, v1.CheckState_CHECK_STATE_AVAILABLE, 0},
		"by a group":      {map[string]string{"clients": `[]`, "groups": `[{"id":354,"company_id":"153561"}]`}, v1.CheckState_CHECK_STATE_AVAILABLE, 0},
		"an empty desk":   {map[string]string{"clients": `[]`, "groups": `[]`}, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a wrong key":     {map[string]string{"clients": refused(112)}, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"without access":  {map[string]string{"clients": refused(115)}, v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"too fast":        {map[string]string{"clients": refused(121)}, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"a server error":  {map[string]string{"clients": refused(111)}, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"a failed client": {map[string]string{"clients": listed, "client": refused(121)}, v1.CheckState_CHECK_STATE_UNKNOWN, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.replies, func(t *testing.T, executor integrations.Executor, _ *desk) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion, Access: integrations.ByCredentials(credentials)},
				})
				if err != nil {
					t.Fatal(err)
				}
				if report.GetAccess() != test.access || report.GetIssue().GetKind() != test.issue || (test.issue == 0) != (report.GetAccountId() == company) {
					t.Errorf("report = %v", report)
				}
			})
		})
	}
}

func TestARefusalCarriesItsCode(t *testing.T) {
	each(t, map[string]string{"clients": refused(121)}, func(t *testing.T, executor integrations.Executor, _ *desk) {
		read, err := executor.ReadImportPage(t.Context(), page(""))
		if err != nil || read.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_THROTTLED || read.GetIssue().GetErrorCode() != 121 {
			t.Errorf("page = %v, %v", read, err)
		}
	})
}

func TestATransportErrorKeepsTheKey(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, d *desk) {
		d.down = true
		report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion, Access: integrations.ByCredentials(credentials)},
		})
		if strings.Contains(fmt.Sprint(report, err), apiToken) || report.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE {
			t.Errorf("report = %v, %v", report, err)
		}
	})
}

func page(checkpoint string) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion, Id: company, Access: integrations.ByCredentials(credentials)}, StreamId: "clients", SyncMode: "all",
		Checkpoint: []byte(checkpoint),
	}
}

func TestClientsAreRead(t *testing.T) {
	each(t, map[string]string{"clients": `[
		{"id":2,"name":"Ada  King Lovelace","emails":"ada@example.com","phone":"79254697403","tickets":[1]},
		{"id":3,"name":"Grace","emails":null,"phone":"442079460958"},
		{"id":17,"name":"Nobody","emails":null,"phone":null,"tickets":[]}]`},
		func(t *testing.T, executor integrations.Executor, d *desk) {
			read, err := executor.ReadImportPage(t.Context(), page(""))
			if err != nil || !read.GetComplete() || len(read.GetCheckpoint()) != 0 || len(read.GetOperations()) != 3 {
				t.Fatalf("page = %v, %v", read, err)
			}
			first, second := read.GetOperations()[0].GetCustomer(), read.GetOperations()[1].GetCustomer()
			if first.GetExternalId() != "2" || first.GetEmail() != "ada@example.com" || first.GetPhone() != "+79254697403" ||
				first.GetFirstName() != "Ada" || first.GetLastName() != "King Lovelace" || first.GetEmailSubscription() != nil {
				t.Errorf("first = %v", first)
			}
			if second.GetPhone() != "442079460958" || second.GetEmail() != "" || second.GetLastName() != "" {
				t.Errorf("second = %v", second)
			}
			if read.GetOperations()[2].GetSkipped().GetExternalId() != "17" {
				t.Errorf("third = %v", read.GetOperations()[2])
			}
			if d.forms["clients"].Get("offset") != "0" {
				t.Errorf("form = %v", d.forms["clients"])
			}
		})
}

func TestAFullPageIsFollowedByTheNext(t *testing.T) {
	rows := make([]string, 100)
	for i := range rows {
		rows[i] = fmt.Sprintf(`{"id":%d,"emails":"p%d@example.com"}`, i+101, i)
	}
	each(t, map[string]string{"clients": "[" + strings.Join(rows, ",") + "]"}, func(t *testing.T, executor integrations.Executor, d *desk) {
		read, err := executor.ReadImportPage(t.Context(), page(`{"p":1,"f":"1"}`))
		if err != nil || read.GetComplete() || len(read.GetOperations()) != 100 || d.forms["clients"].Get("offset") != "1" {
			t.Fatalf("page = %v, %v", read.GetCheckpoint(), err)
		}
		// The same page again would be read for ever.
		if _, err := executor.ReadImportPage(t.Context(), page(string(read.GetCheckpoint()))); err == nil {
			t.Error("a list that does not move on was accepted")
		}
		if read, err := executor.ReadImportPage(t.Context(), page("x")); err != nil || read.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSUPPORTED {
			t.Errorf("a wrong checkpoint: %v, %v", read.GetIssue(), err)
		}
	})
}

func created(secret, status string) string {
	return fmt.Sprintf(`{"secret":%q,"ticket":{"id":12,"status_id":%s,"subject":"First msg","message":"Private text","email":"ada@example.com"},
		"client":{"id":2,"emails":[{"email":"ada@example.com"}]},"custom_blocks":[{"secret_key":"block-secret"}]}`, secret, status)
}

func changed(before, after string) string {
	return fmt.Sprintf(`{"secret":%q,"trigger":{"id":204232,"trigger_id":null,"user_id":2,"ticket_id":12,
		"data":[{"target":"status_id","value":"2"}],"changed_at":"2026-12-01 13:00:00","old_status":%s,"new_status":%s}}`, applicationID, before, after)
}

func deliver(t *testing.T, executor integrations.Executor, setting, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook",
		Body: []byte(body), Settings: map[string]string{"applicationId": setting},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestADeliveryIsCheckedByTheApplicationID(t *testing.T) {
	const (
		verified    = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
		unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		unsupported = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	)
	for name, test := range map[string]struct {
		setting, body string
		outcome       v1.CallbackOutcome
		delivery      string
	}{
		"created":             {applicationID, created(applicationID, "8"), verified, "12:opened"},
		"solved":              {applicationID, changed("1", `"2"`), verified, "12:closed:204232"},
		"closed":              {applicationID, changed("6", "3"), verified, "12:closed:204232"},
		"solved, then closed": {applicationID, changed("2", "3"), unsupported, ""},
		"reopened":            {applicationID, changed("2", "1"), unsupported, ""},
		"spam":                {applicationID, created(applicationID, "7"), unsupported, ""},
		"a mailing":           {applicationID, created(applicationID, "9"), unsupported, ""},
		"a comment":           {applicationID, `{"secret":"` + applicationID + `","comment":{"id":5,"ticket_id":12}}`, unsupported, ""},
		"spam, then closed":   {applicationID, changed("7", "3"), unsupported, ""},
		"merged, then closed": {applicationID, changed("10", "3"), unsupported, ""},
		"a number for an id":  {"321", `{"secret":321,"ticket":{"id":12,"status_id":8}}`, verified, "12:opened"},
		"a wrong number":      {"321", `{"secret":322,"ticket":{"id":12,"status_id":8}}`, unauthentic, ""},
		"a list for an id":    {"321", `{"secret":[321],"ticket":{"id":12,"status_id":8}}`, unauthentic, ""},
		"a wrong id":          {applicationID, created("guess", "8"), unauthentic, ""},
		"no id set":           {"", created("", "8"), unauthentic, ""},
		"a form":              {applicationID, `secret=` + applicationID, malformed, ""},
		"no ticket id":        {applicationID, `{"secret":"` + applicationID + `","ticket":{"status_id":8}}`, malformed, ""},
		"a ping with a ticket": {applicationID, `{"ping":1796119200,"ticket":{"id":12,"status_id":8}}`,
			unauthentic, ""},
		"a ping with a wrong id": {applicationID, `{"ping":1796119200,"secret":"guess"}`, unauthentic, ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, d *desk) {
				response := deliver(t, executor, test.setting, test.body)
				references := response.GetBusinessEvents().GetNotificationReferences()
				if response.GetOutcome() != test.outcome || (test.delivery == "") != (len(references) == 0) || len(d.forms) != 0 {
					t.Fatalf("response = %v", response)
				}
				if test.delivery == "" {
					return
				}
				if references[0].GetDeliveryId() != test.delivery || references[0].GetId() != "12" {
					t.Errorf("reference = %v", references[0])
				}
				for _, private := range []string{"ada@example.com", "Private text", "First msg", "block-secret", applicationID} {
					if strings.Contains(fmt.Sprint(response), private) || strings.Contains(string(references[0].GetFacts()), private) {
						t.Errorf("the answer keeps %q", private)
					}
				}
			})
		})
	}
}

// Usedesk saves the address only when its ping is taken, which may be before the id is entered here.
func TestThePingOfANewAddressIsTaken(t *testing.T) {
	for name, test := range map[string]struct{ setting, body string }{
		"before the id is entered": {"", `{"ping":1796119200}`},
		"after it":                 {applicationID, `{"ping":1796119200}`},
		"with the id":              {applicationID, `{"ping":1796119200,"secret":"` + applicationID + `"}`},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *desk) {
				response := deliver(t, executor, test.setting, test.body)
				if response.GetOutcome() != v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED || response.GetChallenge().GetStatusCode() != http.StatusOK {
					t.Errorf("response = %v", response)
				}
			})
		})
	}
}

// ticketOf is a ticket with a client's message, an agent's reply listed first, and its history.
func ticketOf(status, person, starter string) string {
	return fmt.Sprintf(`{"ticket":{"id":12,"status_id":%s,"subject":"First msg","client_id":%s,"company_id":153561,
		"published_at":"2026-12-01 10:00:00",
		"comments":[{"id":8,"message":"Private text","from":"user"},{"id":7,"message":"Private text","from":%q}],
		"changes":[{"id":204230,"changed_at":"2026-12-01 10:00:01","old_status":0,"new_status":8},
			{"id":204232,"changed_at":"2026-12-01 13:00:00","old_status":1,"new_status":2}]}}`, status, person, starter)
}

// read delivers a body and resolves what it refers to.
func read(t *testing.T, executor integrations.Executor, body, account string) (*v1.ResolveNotificationResponse, error) {
	t.Helper()
	reference := deliver(t, executor, applicationID, body).GetBusinessEvents().GetNotificationReferences()[0]
	return executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: reference,
	})
}

func resolve(t *testing.T, executor integrations.Executor, body, account string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := read(t, executor, body, account)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestATicketEventIsAboutItsClient(t *testing.T) {
	const byPhone = `[{"client":{"id":2,"name":"Ada","company_id":153561,"emails":[],"phones":[{"phone":""},{"phone":"79254697403"}]}}]`
	for name, test := range map[string]struct{ body, client, action, at, traits, phone string }{
		"opened":   {created(applicationID, "8"), ada, "Ticket Opened", "2026-12-01T10:00:00Z", "map[email:ada@example.com firstName:Ada lastName:Lovelace]", ""},
		"closed":   {changed("1", "2"), ada, "Ticket Closed", "2026-12-01T13:00:00Z", "map[email:ada@example.com firstName:Ada lastName:Lovelace]", ""},
		"by phone": {changed("1", "2"), byPhone, "Ticket Closed", "2026-12-01T13:00:00Z", "map[firstName:Ada phone:+79254697403]", "+79254697403"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]string{"ticket": ticketOf("2", "2", "client"), "client": test.client}, func(t *testing.T, executor integrations.Executor, d *desk) {
				items := resolve(t, executor, test.body, company).GetOperations().GetItems()
				if len(items) != 2 || items[1].GetTrack().GetAction() != test.action || items[0].GetUserId() != "" || items[1].GetPhone() != test.phone ||
					items[1].GetOccurredAt().AsTime().Format(time.RFC3339) != test.at {
					t.Fatalf("items = %v", items)
				}
				var traits, properties map[string]any
				_ = json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits)
				_ = json.Unmarshal(items[1].GetTrack().GetPropertiesJson(), &properties)
				if fmt.Sprint(traits) != test.traits || fmt.Sprint(properties) != "map[ticketId:12]" {
					t.Errorf("traits %v, properties %v", traits, properties)
				}
				if d.forms["ticket"].Get("ticket_id") != "12" || d.forms["client"].Get("client_id") != "2" {
					t.Errorf("forms = %v", d.forms)
				}
			})
		})
	}
}

func TestATicketEventTellsWhereItsClientLives(t *testing.T) {
	for name, test := range map[string]struct {
		addresses     string
		city, country any
	}{
		"a city":                  {`[{"country":"","city":" Самара ","address":"ул. Ленина, 1"}]`, "Самара", nil},
		"no address":              {`[]`, nil, nil},
		"nulls":                   {`[{"country":null,"city":null}]`, nil, nil},
		"a country in Russian":    {`[{"country":"Россия","city":"Самара"}]`, "Самара", "RU"},
		"in English":              {`[{"country":"kazakhstan"}]`, nil, "KZ"},
		"a code":                  {`[{"country":"by","city":"Минск"}]`, "Минск", "BY"},
		"an everyday name":        {`[{"country":"США"}]`, nil, "US"},
		"an abbreviation":         {`[{"country":"ОАЭ"}]`, nil, "AE"},
		"an official name":        {`[{"country":"Российская Федерация"}]`, nil, "RU"},
		"an unknown country":      {`[{"country":"Нарния","city":"Самара"}]`, "Самара", nil},
		"no country's code":       {`[{"country":"ZZ"}]`, nil, nil},
		"a withdrawn code":        {`[{"country":"SU"}]`, nil, nil},
		"no one country":          {`[{"country":"UN"}]`, nil, nil},
		"an island of another":    {`[{"country":"AC"}]`, nil, nil},
		"another everyday name":   {`[{"country":"Южная Корея"}]`, nil, "KR"},
		"one address, not two":    {`[{"city":"Самара"},{"country":"Казахстан","city":"Алматы"}]`, "Самара", nil},
		"the first that says any": {`[{"country":"","city":""},{"city":"Казань"},{"city":"Самара"}]`, "Казань", nil},
	} {
		t.Run(name, func(t *testing.T) {
			person := strings.Replace(ada, `"phones":`, `"addresses":`+test.addresses+`,"phones":`, 1)
			each(t, map[string]string{"ticket": ticketOf("2", "2", "client"), "client": person}, func(t *testing.T, executor integrations.Executor, _ *desk) {
				items := resolve(t, executor, changed("1", "2"), company).GetOperations().GetItems()
				if len(items) != 2 {
					t.Fatalf("items = %v", items)
				}
				var traits map[string]any
				if err := json.Unmarshal(items[0].GetIdentify().GetTraitsJson(), &traits); err != nil {
					t.Fatal(err)
				}
				if traits["city"] != test.city || traits["country"] != test.country || traits["address"] != nil {
					t.Errorf("traits = %v", traits)
				}
			})
		})
	}
}

// The sample in Usedesk's documentation leaves open whether the messages and the history stand in the ticket or
// beside it.
func TestATicketWithItsHistoryBesideIt(t *testing.T) {
	beside := func(starter string) string {
		inside := ticketOf("2", "2", starter)
		return strings.Replace(strings.TrimSuffix(inside, "}"), `"comments":`, `"rights":"write"},"comments":`, 1)
	}
	for starter, recorded := range map[string]int{"client": 2, "user": 1} {
		t.Run(starter, func(t *testing.T) {
			each(t, map[string]string{"ticket": beside(starter), "client": ada}, func(t *testing.T, executor integrations.Executor, _ *desk) {
				if items := resolve(t, executor, changed("1", "2"), company).GetOperations().GetItems(); len(items) != recorded {
					t.Errorf("items = %v", items)
				}
			})
		})
	}
}

// Every closing would be dropped in silence if an answer without the history read as one without the closing.
func TestATicketWithoutItsHistory(t *testing.T) {
	each(t, map[string]string{"ticket": strings.Replace(ticketOf("2", "2", "client"), `"changes"`, `"history"`, 1), "client": ada},
		func(t *testing.T, executor integrations.Executor, _ *desk) {
			if response, err := read(t, executor, changed("1", "2"), company); err == nil {
				t.Errorf("response = %v", response)
			}
		})
}

func TestThePhoneOfAClientWithoutAnEmail(t *testing.T) {
	for numbers, want := range map[string]string{
		`{"phone":"375291234567"}`:                        "+375291234567",
		`{"phone":"99890123456"},{"phone":"79254697403"}`: "+79254697403",
		`{"phone":"442079460958"}`:                        "442079460958",
		`{"phone":""},{"phone":"37360123456"}`:            "+37360123456",
		`{"phone":"87011234567"}`:                         "+77011234567",
	} {
		t.Run(want, func(t *testing.T) {
			person := `[{"client":{"id":2,"company_id":153561,"emails":[],"phones":[` + numbers + `]}}]`
			each(t, map[string]string{"ticket": ticketOf("2", "2", "client"), "client": person}, func(t *testing.T, executor integrations.Executor, _ *desk) {
				items := resolve(t, executor, changed("1", "2"), company).GetOperations().GetItems()
				if len(items) != 2 || items[0].GetPhone() != want || items[1].GetPhone() != want {
					t.Errorf("items = %v", items)
				}
			})
		})
	}
}

func TestATicketThatIsNotRecorded(t *testing.T) {
	skipped := func(r *v1.ResolveNotificationResponse) bool {
		items := r.GetOperations().GetItems()
		return len(items) == 1 && items[0].GetIgnore() != nil
	}
	ignored := func(reason v1.NotificationIgnoreReason) func(*v1.ResolveNotificationResponse) bool {
		return func(r *v1.ResolveNotificationResponse) bool { return r.GetIgnored() == reason }
	}
	issue := func(kind v1.IssueKind) func(*v1.ResolveNotificationResponse) bool {
		return func(r *v1.ResolveNotificationResponse) bool {
			return r.GetIssue().GetKind() == kind && r.GetResult() == nil
		}
	}
	notFound := ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND)
	fine := ticketOf("2", "2", "client")
	for name, test := range map[string]struct {
		ticket, client, account string
		check                   func(*v1.ResolveNotificationResponse) bool
	}{
		"gone":                {refused(113), ada, company, notFound},
		"its client gone":     {fine, refused(119), company, notFound},
		"out of sight":        {refused(115), ada, company, ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED)},
		"too fast":            {refused(121), ada, company, issue(v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"client too fast":     {fine, refused(121), company, issue(v1.IssueKind_ISSUE_KIND_THROTTLED)},
		"no ticket in it":     {`{}`, ada, company, issue(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE)},
		"another account":     {fine, ada, "7", issue(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS)},
		"merged":              {ticketOf("10", "2", "client"), ada, company, skipped},
		"started by an agent": {ticketOf("2", "2", "user"), ada, company, skipped},
		"no client":           {ticketOf("2", "null", "client"), ada, company, skipped},
		"no such change":      {strings.Replace(fine, "204232", "204299", 1), ada, company, skipped},
		"a spammer":           {fine, strings.Replace(ada, `"spammer":0`, `"spammer":1`, 1), company, skipped},
		"no address":          {fine, `[{"client":{"id":2,"company_id":153561,"emails":[],"phones":[]}}]`, company, skipped},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]string{"ticket": test.ticket, "client": test.client}, func(t *testing.T, executor integrations.Executor, _ *desk) {
				if response := resolve(t, executor, changed("1", "2"), test.account); !test.check(response) {
					t.Errorf("response = %v", response)
				}
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	if err := registry.Register(usedesk.New(&http.Client{Transport: &desk{replies: map[string]string{"clients": listed, "client": ada}}})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, usedesk.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE || report.GetAccountId() != company {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}
