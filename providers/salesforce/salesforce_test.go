package salesforce_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/salesforce"
)

const (
	organizationID = "00Dxx0000001gPLEAY"
	tokenPath      = "/services/oauth2/token"
	contactPath    = "/services/data/v66.0/sobjects/Contact/describe"
	leadPath       = "/services/data/v66.0/sobjects/Lead/describe"
	readContacts   = "/services/data/v66.0/composite/sobjects/Contact"
	readLeads      = "/services/data/v66.0/composite/sobjects/Lead"
	queryPath      = "/services/data/v66.0/query"
	tokenAnswer    = `{"access_token":"example-token","id":"https://login.salesforce.com/id/` + organizationID + `/005xx000001SwiUAAS","token_type":"Bearer"}`
	personFields   = `{"name":"Id","type":"id"},{"name":"Email","type":"email"},{"name":"Phone","type":"phone"},{"name":"MobilePhone","type":"phone"},
		{"name":"FirstName","type":"string"},{"name":"LastName","type":"string"},{"name":"HasOptedOutOfEmail","type":"boolean"}`
)

// organization answers by path; a request without the token, or to another host, fails.
type organization map[string]func(req *http.Request, body string) (int, string)

func says(status int, answer string) func(*http.Request, string) (int, string) {
	return func(*http.Request, string) (int, string) { return status, answer }
}

func (o organization) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	if req.URL.Scheme != "https" || req.URL.Host != "example.my.salesforce.com" {
		return nil, fmt.Errorf("unexpected host %s", req.URL.Host)
	}
	if req.URL.Path != tokenPath && req.Header.Get("Authorization") != "Bearer example-token" {
		return nil, fmt.Errorf("no token")
	}
	status, answer := http.StatusNotFound, `[{"errorCode":"NOT_FOUND"}]`
	if known, ok := o[req.URL.Path]; ok {
		status, answer = known(req, string(body))
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func each(t *testing.T, org organization, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	if org[tokenPath] == nil {
		org[tokenPath] = says(200, tokenAnswer)
	}
	registry := executor.NewRegistry()
	if err := registry.Register(salesforce.New(&http.Client{Transport: org})); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) { run(t, executor) })
	}
}

var app = map[string]string{"domain": "example.my.salesforce.com", "consumerKey": "example-key", "consumerSecret": "example-secret"}

func read(t *testing.T, executor integrations.Executor, change func(*v1.ReadImportPageRequest)) *v1.ReadImportPageResponse {
	t.Helper()
	req := &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: salesforce.ID, SettingsVersion: salesforce.SettingsVersion, Id: organizationID, Access: integrations.ByCredentials(app)}, StreamId: "contacts", SyncMode: "all",
	}
	if change != nil {
		change(req)
	}
	page, err := executor.ReadImportPage(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func id(n int) string { return fmt.Sprintf("003%015d", n) }

// oneContact is an organization with one contact, whose fields are described and answered as given.
func oneContact(described, values string) organization {
	return organization{
		queryPath:    says(200, `{"records":[{"Id":"`+id(1)+`","SystemModstamp":"2026-12-01T10:00:00.000+0000"}]}`),
		contactPath:  says(200, `{"fields":[`+personFields+described+`]}`),
		readContacts: says(200, `[{"Id":"`+id(1)+`","Email":"ada@example.com"`+values+`}]`),
	}
}

func TestAContactIsReadWithTheFieldsTheUserMaySee(t *testing.T) {
	org := oneContact(`,{"name":"Title","type":"string"},{"name":"Birthdate","type":"date"},{"name":"Score__c","type":"double","custom":true},
		{"name":"Address__c","type":"address","custom":true},{"name":"Notes__c","type":"textarea","length":255,"custom":true},{"name":"History__c","type":"textarea","length":32768,"custom":true}`,
		`,"Phone":"(202) 555-0144","MobilePhone":"+44 20 7946 0958","FirstName":"Ada","LastName":"Lovelace","Title":"Countess","Score__c":7.5,"HasOptedOutOfEmail":false,
		"Notes__c":"`+strings.Repeat("a", 2000)+`"`)
	var asked struct{ IDs, Fields []string }
	answer := org[readContacts]
	org[readContacts] = func(req *http.Request, body string) (int, string) {
		if err := json.Unmarshal([]byte(body), &asked); err != nil {
			t.Error(err)
		}
		return answer(req, body)
	}
	each(t, org, func(t *testing.T, executor integrations.Executor) {
		page := read(t, executor, nil)
		if !page.GetComplete() || len(page.GetOperations()) != 1 {
			t.Fatalf("page = %v", page)
		}
		for name, want := range map[string]bool{"Email": true, "Title": true, "Score__c": true, "Birthdate": false, "Address__c": false, "History__c": false, "Department": false} {
			if slices.Contains(asked.Fields, name) != want {
				t.Errorf("asked for %v: %s is wrong", asked.Fields, name)
			}
		}
		person := page.GetOperations()[0].GetCustomer()
		if person.GetExternalId() != id(1) || person.GetEmail() != "ada@example.com" || person.GetPhone() != "+442079460958" ||
			person.GetFirstName() != "Ada" || person.GetLastName() != "Lovelace" || person.GetEmailSubscription() != nil {
			t.Errorf("person = %v", person)
		}
		if properties := person.GetProperties(); len(properties) != 2 || properties["custom.Title"].GetStringValue() != "Countess" || properties["custom.Score__c"].GetNumberValue() != 7.5 {
			t.Errorf("properties = %v", properties)
		}
	})
}

func TestEmailSubscription(t *testing.T) {
	const agreement = `,{"name":"Agreed__c","type":"boolean","custom":true},{"name":"Agreed_On__c","type":"date","custom":true},
		{"name":"DoNotCall","type":"boolean"},{"name":"Mailable__c","type":"boolean","custom":true,"calculated":true},{"name":"Asked__c","type":"boolean","custom":true,"defaultValue":true}`
	subscribed, unsubscribed := v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED, v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED
	for name, test := range map[string]struct {
		consentField, values string
		want                 v1.EmailSubscriptionState
		issue                v1.IssueKind
	}{
		"never asked":                 {"", `,"HasOptedOutOfEmail":false,"Agreed__c":true`, 0, 0},
		"agreed":                      {"Agreed__c", `,"HasOptedOutOfEmail":false,"Agreed__c":true`, subscribed, 0},
		"an unchecked box":            {"Agreed__c", `,"HasOptedOutOfEmail":false,"Agreed__c":false`, 0, 0},
		"opted out":                   {"", `,"HasOptedOutOfEmail":true`, unsubscribed, 0},
		"opted out after an answer":   {"Agreed__c", `,"HasOptedOutOfEmail":true,"Agreed__c":true`, unsubscribed, 0},
		"a field that does not exist": {"Missing__c", ``, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a box of Salesforce's own":   {"DoNotCall", ``, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a formula":                   {"Mailable__c", ``, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a box checked by default":    {"Asked__c", ``, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a field that is no checkbox": {"Agreed_On__c", ``, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, oneContact(agreement, test.values), func(t *testing.T, executor integrations.Executor) {
				page := read(t, executor, func(req *v1.ReadImportPageRequest) {
					req.Parameters = map[string]string{"consentField": test.consentField}
				})
				if page.GetIssue().GetKind() != test.issue {
					t.Fatalf("issue = %v", page.GetIssue().GetKind())
				}
				if test.issue == 0 {
					if got := page.GetOperations()[0].GetCustomer().GetEmailSubscription(); got.GetState() != test.want || got.GetRecordedAt() != nil {
						t.Errorf("subscription = %v", got)
					}
				}
			})
		})
	}
}

// An opt-out the user may not see stops the import: the person would come as one who never refused.
func TestAHiddenOptOutStopsTheImport(t *testing.T) {
	org := oneContact("", "")
	org[contactPath] = says(200, `{"fields":[{"name":"Id","type":"id"},{"name":"Email","type":"email"}]}`)
	each(t, org, func(t *testing.T, executor integrations.Executor) {
		if page := read(t, executor, nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED {
			t.Errorf("page = %v", page)
		}
	})
}

var (
	idAfter = regexp.MustCompile(`Id > '([a-zA-Z0-9]+)'`)
	moment  = regexp.MustCompile(`SystemModstamp (>=|<|>) (\S+?)(\)| |$)`)
)

// people is an organization whose contacts last changed at the given moments. It answers the
// queries of the adapter by their conditions and order.
func people(t *testing.T, moments []time.Time) organization {
	org := oneContact("", "")
	org[queryPath] = func(req *http.Request, _ string) (int, string) {
		query := req.URL.Query().Get("q")
		after := ""
		if match := idAfter.FindStringSubmatch(query); match != nil {
			after = match[1]
		}
		bounds := map[string]time.Time{}
		for _, match := range moment.FindAllStringSubmatch(query, -1) {
			at, err := time.Parse(time.RFC3339, match[2])
			if err != nil {
				t.Errorf("query = %s", query)
			}
			bounds[match[1]] = at
		}
		type row struct {
			id string
			at time.Time
		}
		var rows []row
		for n, at := range moments {
			row := row{id(n), at}
			switch from, windowed := bounds["<"]; {
			case !windowed:
				if row.id <= after {
					continue
				}
			case !at.Before(from):
				continue
			case after == "" && at.Before(bounds[">="]):
				continue
			case after != "" && (at.Before(bounds[">="]) || (!at.After(bounds[">"]) && row.id <= after)):
				continue
			}
			rows = append(rows, row)
		}
		if strings.Contains(query, "ORDER BY SystemModstamp, Id") {
			slices.SortStableFunc(rows, func(a, b row) int { return a.at.Compare(b.at) })
		} else if !strings.Contains(query, "ORDER BY Id") {
			t.Errorf("query = %s", query)
		}
		var records []string
		limit, err := strconv.Atoi(query[strings.LastIndex(query, " ")+1:])
		if err != nil {
			t.Errorf("query = %s", query)
		}
		for _, row := range rows[:min(len(rows), limit)] {
			records = append(records, fmt.Sprintf(`{"Id":%q,"SystemModstamp":%q}`, row.id, row.at.Format("2006-01-02T15:04:05.000-0700")))
		}
		return 200, `{"records":[` + strings.Join(records, ",") + `]}`
	}
	org[readContacts] = func(_ *http.Request, body string) (int, string) {
		var asked struct{ IDs []string }
		_ = json.Unmarshal([]byte(body), &asked)
		var records []string
		for _, id := range asked.IDs {
			records = append(records, fmt.Sprintf(`{"Id":%q}`, id))
		}
		return 200, `[` + strings.Join(records, ",") + `]`
	}
	return org
}

func readAll(t *testing.T, executor integrations.Executor, window *v1.ImportReadWindow, between func(page int)) map[string]bool {
	t.Helper()
	seen := map[string]bool{}
	var checkpoint []byte
	for number := range 20 {
		page := read(t, executor, func(req *v1.ReadImportPageRequest) { req.Checkpoint, req.Window = checkpoint, window })
		if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
			t.Fatalf("issue = %v", page.GetIssue().GetKind())
		}
		for _, operation := range page.GetOperations() {
			seen[operation.GetCustomer().GetExternalId()] = true
		}
		if page.GetComplete() {
			return seen
		}
		checkpoint = page.GetCheckpoint()
		between(number)
	}
	t.Fatal("the read does not end")
	return nil
}

func TestEveryRecordIsRead(t *testing.T) {
	each(t, people(t, make([]time.Time, 250)), func(t *testing.T, executor integrations.Executor) {
		if seen := readAll(t, executor, nil, func(int) {}); len(seen) != 250 {
			t.Errorf("read %d of 250", len(seen))
		}
	})
}

// 230 contacts changed in the period, 150 of them at one moment. Contacts already read change again
// between the pages and leave it, which must hide none of the others.
func TestChangesAreReadWithoutGaps(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	until := from.Add(time.Hour)
	moments := []time.Time{from.Add(-time.Hour), until}
	for n := range 230 {
		moments = append(moments, from.Add(time.Duration(max(0, n-150))*time.Second))
	}
	each(t, people(t, moments), func(t *testing.T, executor integrations.Executor) {
		original := slices.Clone(moments)
		defer copy(moments, original)
		seen := readAll(t, executor, &v1.ImportReadWindow{UpdatedFrom: from.Format(time.RFC3339Nano), UpdatedUntil: until.Format(time.RFC3339Nano)},
			func(page int) { moments[2+page] = until.Add(time.Minute) })
		if len(seen) != 230 || seen[id(0)] || seen[id(1)] {
			t.Errorf("read %d of the 230 changed in the period", len(seen))
		}
	})
}

// A change is stamped before it is committed, so one just before the period may never have been read.
func TestAReadOfChangesStartsBeforeItsPeriod(t *testing.T) {
	from := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	each(t, people(t, []time.Time{from.Add(-5 * time.Minute)}), func(t *testing.T, executor integrations.Executor) {
		window := &v1.ImportReadWindow{UpdatedFrom: from.Format(time.RFC3339Nano), UpdatedUntil: from.Add(time.Hour).Format(time.RFC3339Nano)}
		if seen := readAll(t, executor, window, func(int) {}); len(seen) != 1 {
			t.Errorf("read %v", seen)
		}
	})
}

func TestTheQueryOfALaterPage(t *testing.T) {
	var query string
	org := oneContact("", "")
	org[queryPath] = func(req *http.Request, _ string) (int, string) {
		query = req.URL.Query().Get("q")
		return 200, `{"records":[]}`
	}
	each(t, org, func(t *testing.T, executor integrations.Executor) {
		read(t, executor, func(req *v1.ReadImportPageRequest) {
			req.StreamId, req.Checkpoint = "leads", []byte(`{"at":"2026-12-01T10:30:00.000Z","id":"`+id(7)+`"}`)
			req.Window = &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z", UpdatedUntil: "2026-12-01T11:00:00Z"}
		})
		want := "SELECT Id, SystemModstamp FROM Lead WHERE IsConverted = false AND SystemModstamp < 2026-12-01T11:00:00.000Z" +
			" AND SystemModstamp >= 2026-12-01T10:30:00.000Z AND (SystemModstamp > 2026-12-01T10:30:00.000Z OR Id > '" + id(7) + "')" +
			" ORDER BY SystemModstamp, Id LIMIT 100"
		if query != want {
			t.Errorf("query = %s\nwant    %s", query, want)
		}
	})
}

// 100 people with 60 full fields make more than one answer of the executor may carry.
func TestAPageOfFullRecordsIsSplit(t *testing.T) {
	var fields, values strings.Builder
	for n := range 60 {
		fmt.Fprintf(&fields, `,{"name":"Text_%d__c","type":"string","custom":true}`, n)
		fmt.Fprintf(&values, `,"Text_%d__c":%q`, n, strings.Repeat("a", 512))
	}
	org := people(t, make([]time.Time, 150))
	org[contactPath] = says(200, `{"fields":[`+personFields+fields.String()+`]}`)
	org[readContacts] = func(_ *http.Request, body string) (int, string) {
		var asked struct{ IDs []string }
		_ = json.Unmarshal([]byte(body), &asked)
		var records []string
		for _, id := range asked.IDs {
			records = append(records, fmt.Sprintf(`{"Id":%q%s}`, id, values.String()))
		}
		return 200, `[` + strings.Join(records, ",") + `]`
	}
	each(t, org, func(t *testing.T, executor integrations.Executor) {
		if seen := readAll(t, executor, nil, func(int) {}); len(seen) != 150 {
			t.Errorf("read %d of 150", len(seen))
		}
	})
}

func TestLeadsAreReadUntilTheyConvert(t *testing.T) {
	var query string
	org := organization{
		queryPath: func(req *http.Request, _ string) (int, string) {
			query = req.URL.Query().Get("q")
			return 200, `{"records":[{"Id":"` + id(1) + `","SystemModstamp":"2026-12-01T10:00:00.000+0000"},{"Id":"` + id(2) + `","SystemModstamp":"2026-12-01T10:00:00.000+0000"}]}`
		},
		leadPath:  says(200, `{"fields":[`+personFields+`,{"name":"Status","type":"picklist"}]}`),
		readLeads: says(200, `[{"Id":"`+id(1)+`","Status":"Working"},null]`),
	}
	each(t, org, func(t *testing.T, executor integrations.Executor) {
		page := read(t, executor, func(req *v1.ReadImportPageRequest) { req.StreamId = "leads" })
		if !strings.Contains(query, "FROM Lead WHERE IsConverted = false") || len(page.GetOperations()) != 1 ||
			page.GetOperations()[0].GetCustomer().GetProperties()["custom.Status"].GetStringValue() != "Working" {
			t.Errorf("query %q gave %v", query, page)
		}
	})
}

func TestCheckConnection(t *testing.T) {
	for name, test := range map[string]struct {
		domain, token string
		tokenStatus   int
		query         string
		queryStatus   int
		issue, stream v1.IssueKind
	}{
		"available":            {"", tokenAnswer, 200, `{"records":[]}`, 200, 0, 0},
		"another host":         {"example.com", tokenAnswer, 200, ``, 200, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 0},
		"a host made to match": {"example.com/.my.salesforce.com", tokenAnswer, 200, ``, 200, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 0},
		"a wrong secret":       {"", `{"error":"invalid_client"}`, 400, ``, 200, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 0},
		"no user to run as":    {"", `{"error":"invalid_grant"}`, 400, ``, 200, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, 0},
		"too many logins":      {"", `{"error":"invalid_grant","error_description":"login rate exceeded"}`, 400, ``, 200, v1.IssueKind_ISSUE_KIND_THROTTLED, 0},
		"a hidden opt-out":     {"", tokenAnswer, 200, `[{"errorCode":"INVALID_FIELD"}]`, 400, 0, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"no access to objects": {"", tokenAnswer, 200, `[{"errorCode":"INVALID_TYPE"}]`, 400, 0, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"a slow query":         {"", tokenAnswer, 200, `[{"errorCode":"QUERY_TIMEOUT"}]`, 400, 0, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		"out of requests":      {"", tokenAnswer, 200, `[{"errorCode":"REQUEST_LIMIT_EXCEEDED"}]`, 403, 0, v1.IssueKind_ISSUE_KIND_THROTTLED},
	} {
		t.Run(name, func(t *testing.T) {
			org := organization{tokenPath: says(test.tokenStatus, test.token), queryPath: says(test.queryStatus, test.query)}
			each(t, org, func(t *testing.T, executor integrations.Executor) {
				credentials := map[string]string{"domain": app["domain"], "consumerKey": app["consumerKey"], "consumerSecret": app["consumerSecret"]}
				if test.domain != "" {
					credentials["domain"] = test.domain
				}
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: salesforce.ID, SettingsVersion: salesforce.SettingsVersion, Access: integrations.ByCredentials(credentials)},
				})
				if err != nil || report.GetIssue().GetKind() != test.issue {
					t.Fatalf("check returned %v, %v", report, err)
				}
				if test.issue != 0 {
					return
				}
				if report.GetAccountId() != organizationID || len(report.GetImportStreams()) != 3 || report.GetImportStreams()[0].GetIssue().GetKind() != test.stream {
					t.Errorf("report = %v", report)
				}
			})
		})
	}
}

// An app of another organization must not fill the one the records are kept under.
func TestAnotherOrganizationIsRefused(t *testing.T) {
	each(t, oneContact("", ""), func(t *testing.T, executor integrations.Executor) {
		page := read(t, executor, func(req *v1.ReadImportPageRequest) { req.Account.Id = "00Dxx0000009zzzEAA" })
		if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS || len(page.GetOperations()) != 0 {
			t.Errorf("page = %v", page)
		}
	})
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	org := organization{tokenPath: says(200, tokenAnswer), queryPath: says(200, `{"records":[]}`)}
	if err := registry.Register(salesforce.New(&http.Client{Transport: org})); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, salesforce.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: salesforce.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

func TestAPageWithoutItsRecordsIsNotTheEnd(t *testing.T) {
	for body, complete := range map[string]bool{`{"totalSize":0,"done":true,"records":[]}`: true, `{"totalSize":0,"done":true}`: false} {
		each(t, organization{queryPath: says(200, body)}, func(t *testing.T, executor integrations.Executor) {
			if page := read(t, executor, nil); page.GetComplete() != complete || (page.GetIssue() == nil) != complete {
				t.Errorf("%s: page = %v", body, page)
			}
		})
	}
}
