package hubspot_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/providers/hubspot"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	contactsPath = "/crm/objects/2026-09/contacts"
	statusPath   = "/communication-preferences/2026-09/statuses/"
)

// account is a HubSpot account that answers each path with a function of the request's body.
type account map[string]func(req *http.Request, body map[string]any) (int, string)

func (a account) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "api.hubapi.com" || req.Header.Get("Authorization") != "Bearer example-key" {
		return nil, fmt.Errorf("unexpected host or key")
	}
	var body map[string]any
	if req.Body != nil {
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return nil, err
		}
	}
	status, answer := http.StatusNotFound, `{}`
	if respond := a[req.URL.Path]; respond != nil {
		status, answer = respond(req, body)
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

func says(status int, body string) func(*http.Request, map[string]any) (int, string) {
	return func(*http.Request, map[string]any) (int, string) { return status, body }
}

// oneContact is an account whose only contact has the properties given as JSON.
func oneContact(properties, history string) account {
	return account{
		contactsPath: says(200, `{"results":[{"id":"501"}]}`),
		contactsPath + "/batch/read": says(200, `{"status":"COMPLETE","results":[{"id":"501","properties":`+properties+
			`,"propertiesWithHistory":{"hs_email_optout":`+history+`}}]}`),
		"/crm/properties/2026-09/contacts": says(200, `{"results":[
			{"name":"email","type":"string","hubspotDefined":true},
			{"name":"plan","type":"enumeration","hubspotDefined":false},
			{"name":"seats","type":"number","hubspotDefined":false},
			{"name":"vip","type":"bool"},
			{"name":"map","type":"object_coordinates"}]}`),
		"/communication-preferences/2026-09/definitions": says(200, `{"status":"COMPLETE","results":[
			{"id":"11","name":"Newsletter","isActive":true},{"id":"12","name":"One to One","isActive":true},
			{"id":"13","name":"Twice","isActive":true},{"id":"14","name":"Twice","isActive":true},{"id":"15","name":"Retired","isActive":false}]}`),
	}
}

// each runs a test against the adapter embedded and over gRPC.
func each(t *testing.T, hub account, run func(t *testing.T, executor integrations.Executor)) {
	t.Helper()
	registry := executor.NewRegistry()
	if err := registry.Register(hubspot.New(&http.Client{Transport: hub})); err != nil {
		t.Fatal(err)
	}
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) { run(t, executor) })
	}
}

func read(t *testing.T, executor integrations.Executor, change func(*v1.ReadImportPageRequest)) *v1.ReadImportPageResponse {
	t.Helper()
	req := &v1.ReadImportPageRequest{
		Account: &v1.Account{
			ProviderId: hubspot.ID, SettingsVersion: hubspot.SettingsVersion, Id: "42",
			Access: integrations.ByCredentials(map[string]string{"serviceKey": "example-key"}),
		},
		StreamId: "contacts", SyncMode: "all",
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

func TestAContactIsReadWithItsFields(t *testing.T) {
	hub := oneContact(`{"email":"ada@example.com","phone":"+1 (202) 555-0144","firstname":"Ada","lastname":"Lovelace","hs_language":"en-us",
		"lifecyclestage":"customer","hubspot_owner_id":"77","plan":"gold","seats":"12","vip":"true","map":"1,2","hs_email_optout":null}`, `[]`)
	hub[contactsPath] = func(req *http.Request, _ map[string]any) (int, string) {
		if req.URL.Query().Get("after") != "500" {
			t.Errorf("the page does not start at the checkpoint: %s", req.URL.RawQuery)
		}
		return 200, `{"results":[{"id":"501"}],"paging":{"next":{"after":"502"}}}`
	}
	each(t, hub, func(t *testing.T, executor integrations.Executor) {
		page := read(t, executor, func(req *v1.ReadImportPageRequest) { req.Checkpoint = []byte("500") })
		if page.GetComplete() || string(page.GetCheckpoint()) != "502" || len(page.GetOperations()) != 1 {
			t.Fatalf("page = %v", page)
		}
		customer := page.GetOperations()[0].GetCustomer()
		if customer.GetExternalId() != "501" || customer.GetEmail() != "ada@example.com" || customer.GetPhone() != "+12025550144" ||
			customer.GetFirstName() != "Ada" || customer.GetLastName() != "Lovelace" || customer.GetLocale() != "en-us" || customer.GetEmailSubscription() != nil {
			t.Errorf("customer = %v", customer)
		}
		got := map[string]any{}
		for name, value := range customer.GetProperties() {
			got[name] = value.AsInterface()
		}
		want := map[string]any{"custom.lifecyclestage": "customer", "custom.hubspot_owner_id": "77", "custom.plan": "gold", "custom.seats": 12.0, "custom.vip": true}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("properties = %v, want %v", got, want)
		}
	})
}

// HubSpot asks to come back later, so the import must not stop for good.
func TestALockedRecordAndAMovingAccountPass(t *testing.T) {
	for _, status := range []int{423, 477} {
		hub := oneContact(`{"email":"ada@example.com"}`, `[]`)
		hub[contactsPath] = says(status, `{}`)
		each(t, hub, func(t *testing.T, executor integrations.Executor) {
			if page := read(t, executor, nil); page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || page.GetComplete() {
				t.Errorf("%d: page = %v", status, page)
			}
		})
	}
}

// A number typed by hand must not cost the account its contact.
func TestAnInternationalPhoneIsPreferred(t *testing.T) {
	for typed, want := range map[string]string{
		`"phone":"(202) 555-0144"`:                            "(202) 555-0144",
		`"phone":"555-0144","mobilephone":"+44 20 7946 0958"`: "+442079460958",
	} {
		each(t, oneContact(`{"email":"ada@example.com",`+typed+`}`, `[]`), func(t *testing.T, executor integrations.Executor) {
			page := read(t, executor, nil)
			if len(page.GetOperations()) != 1 || page.GetOperations()[0].GetCustomer().GetPhone() != want {
				t.Errorf("%s: page = %v", typed, page)
			}
		})
	}
}

func TestEmailSubscription(t *testing.T) {
	recorded := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	record := func(status, basis string) string {
		return `{"status":"COMPLETE","results":[
			{"subscriptionId":12,"status":"SUBSCRIBED","timestamp":"2026-01-01T00:00:00Z"},
			{"subscriptionId":11,"status":"` + status + `","legalBasis":"` + basis + `","timestamp":"2026-05-01T10:00:00Z"}]}`
	}
	agreed := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED, RecordedAt: timestamppb.New(recorded)}
	refused := &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED, RecordedAt: timestamppb.New(recorded)}
	const optedOut = `[{"value":"true","timestamp":"2026-05-01T10:00:00Z"},{"value":"false","timestamp":"2026-04-01T10:00:00Z"},{"value":"true","timestamp":"2026-03-01T10:00:00Z"}]`
	for name, test := range map[string]struct {
		subscriptionType, optOut, history string
		status                            int
		body                              string
		want                              *v1.EmailSubscription
		issue                             v1.IssueKind
	}{
		"agreed":                       {subscriptionType: "Newsletter", status: 200, body: record("SUBSCRIBED", "CONSENT_WITH_NOTICE"), want: agreed},
		"agreed without a basis":       {subscriptionType: "Newsletter", status: 200, body: record("SUBSCRIBED", ""), want: agreed},
		"subscribed by the account":    {subscriptionType: "Newsletter", status: 200, body: record("SUBSCRIBED", "LEGITIMATE_INTEREST_CLIENT")},
		"unsubscribed":                 {subscriptionType: "Newsletter", status: 200, body: record("UNSUBSCRIBED", ""), want: refused},
		"never asked":                  {subscriptionType: "Newsletter", status: 200, body: record("NOT_SPECIFIED", "")},
		"an address without a status":  {subscriptionType: "Newsletter", status: 400, body: `{}`},
		"opted out of all email":       {subscriptionType: "Newsletter", optOut: "true", history: optedOut, status: 200, body: record("SUBSCRIBED", ""), want: refused},
		"opted out, no type named":     {optOut: "true", history: optedOut, status: 403, body: `{}`, want: refused},
		"no type named":                {status: 403, body: `{}`},
		"the key may not read it":      {subscriptionType: "Newsletter", status: 403, body: `{}`, issue: v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"throttled":                    {subscriptionType: "Newsletter", status: 429, body: `{}`, issue: v1.IssueKind_ISSUE_KIND_THROTTLED},
		"a type HubSpot does not have": {subscriptionType: "Unknown", issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a type no longer active":      {subscriptionType: "Retired", issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"a name of two types":          {subscriptionType: "Twice", issue: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
	} {
		t.Run(name, func(t *testing.T) {
			if test.history == "" {
				test.history = `[]`
			}
			hub := oneContact(`{"email":"ada+news@example.com","hs_email_optout":"`+test.optOut+`"}`, test.history)
			hub[statusPath+"ada+news@example.com"] = says(test.status, test.body)
			each(t, hub, func(t *testing.T, executor integrations.Executor) {
				page := read(t, executor, func(req *v1.ReadImportPageRequest) {
					if test.subscriptionType != "" {
						req.Parameters = map[string]string{"subscriptionType": test.subscriptionType}
					}
				})
				if page.GetIssue().GetKind() != test.issue {
					t.Fatalf("issue = %v, want %v", page.GetIssue().GetKind(), test.issue)
				}
				if test.issue != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
					return
				}
				if got := page.GetOperations()[0].GetCustomer().GetEmailSubscription(); !proto.Equal(got, test.want) {
					t.Errorf("subscription = %v, want %v", got, test.want)
				}
			})
		})
	}
}

// changes is an account whose contacts changed at the given moments, in milliseconds. It searches as
// HubSpot does: a filter on the moment, an order by it and a page by offset.
func changes(t *testing.T, moments []int64) account {
	hub := oneContact(`{}`, `[]`)
	hub[contactsPath] = says(500, `{}`)
	hub[contactsPath+"/search"] = func(_ *http.Request, body map[string]any) (int, string) {
		filters := body["filterGroups"].([]any)[0].(map[string]any)["filters"].([]any)
		bound := func(i int, operator string) int64 {
			filter := filters[i].(map[string]any)
			if filter["propertyName"] != "lastmodifieddate" || filter["operator"] != operator {
				t.Errorf("filter = %v", filter)
			}
			value, _ := strconv.ParseInt(filter["value"].(string), 10, 64)
			return value
		}
		from, until, limit := bound(0, "GTE"), bound(1, "LT"), int(body["limit"].(float64))
		var rows []string
		for id, moment := range moments {
			if moment >= from && moment < until {
				rows = append(rows, fmt.Sprintf(`{"id":"%d","properties":{"lastmodifieddate":"%s"}}`, id, time.UnixMilli(moment).UTC().Format(time.RFC3339Nano)))
			}
		}
		offset := 0
		if after, ok := body["after"].(string); ok {
			offset, _ = strconv.Atoi(after)
		}
		end, next := min(offset+limit, len(rows)), ""
		if end < len(rows) {
			next = fmt.Sprintf(`,"paging":{"next":{"after":"%d"}}`, end)
		}
		return 200, `{"results":[` + strings.Join(rows[offset:end], ",") + `]` + next + `}`
	}
	hub[contactsPath+"/batch/read"] = func(_ *http.Request, body map[string]any) (int, string) {
		var rows []string
		for _, input := range body["inputs"].([]any) {
			rows = append(rows, fmt.Sprintf(`{"id":%q,"properties":{}}`, input.(map[string]any)["id"]))
		}
		return 207, `{"results":[` + strings.Join(rows, ",") + `]}`
	}
	return hub
}

func TestChangesAreReadWithoutGaps(t *testing.T) {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	until := from.Add(time.Hour)
	// One change before the period, 60 apart, 130 at one moment, 30 apart and one at its end.
	moments := []int64{from.UnixMilli() - 1}
	for i := range 60 {
		moments = append(moments, from.UnixMilli()+int64(i))
	}
	for range 130 {
		moments = append(moments, from.UnixMilli()+100)
	}
	for i := range 30 {
		moments = append(moments, from.UnixMilli()+200+int64(i))
	}
	moments = append(moments, until.UnixMilli())
	each(t, changes(t, moments), func(t *testing.T, executor integrations.Executor) {
		// A contact already read changes again after each page and leaves the period. The others move up
		// in the order, and none of them may be skipped.
		original := slices.Clone(moments)
		defer copy(moments, original)
		again := 1
		seen := map[string]bool{}
		var checkpoint []byte
		for range 30 {
			page := read(t, executor, func(req *v1.ReadImportPageRequest) {
				req.Checkpoint = checkpoint
				req.Window = &v1.ImportReadWindow{UpdatedFrom: from.Format(time.RFC3339Nano), UpdatedUntil: until.Format(time.RFC3339Nano)}
			})
			if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_UNSPECIFIED {
				t.Fatalf("issue = %v", page.GetIssue().GetKind())
			}
			for _, operation := range page.GetOperations() {
				seen[operation.GetCustomer().GetExternalId()] = true
			}
			if page.GetComplete() {
				if len(seen) != 220 || seen["0"] || seen["221"] {
					t.Errorf("read %d contacts of the 220 that changed in the period", len(seen))
				}
				return
			}
			if slices.Equal(checkpoint, page.GetCheckpoint()) {
				t.Fatal("the read does not move on")
			}
			checkpoint = page.GetCheckpoint()
			moments[again] = until.UnixMilli() + int64(again)
			again++
		}
		t.Fatal("the read does not end")
	})
}

func TestCheckConnection(t *testing.T) {
	const details = "/account-info/2026-09/details"
	for name, test := range map[string]struct {
		details, contacts int
		access, stream    v1.CheckState
		issue             v1.IssueKind
	}{
		"available":             {200, 200, v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_AVAILABLE, 0},
		"no access to contacts": {200, 403, v1.CheckState_CHECK_STATE_AVAILABLE, v1.CheckState_CHECK_STATE_UNAVAILABLE, 0},
		"revoked key":           {401, 401, v1.CheckState_CHECK_STATE_UNAVAILABLE, 0, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"HubSpot is down":       {502, 502, v1.CheckState_CHECK_STATE_UNKNOWN, 0, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			hub := account{details: says(test.details, `{"portalId":42}`), contactsPath: says(test.contacts, `{"results":[]}`),
				dealsPath: says(200, `{"results":[]}`), pipelinesPath: says(200, `{"results":[]}`)}
			each(t, hub, func(t *testing.T, executor integrations.Executor) {
				report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: hubspot.ID, SettingsVersion: hubspot.SettingsVersion, Access: integrations.ByCredentials(map[string]string{"serviceKey": "example-key"})},
				})
				if err != nil || report.GetAccess() != test.access || report.GetIssue().GetKind() != test.issue {
					t.Fatalf("check returned %v, %v", report, err)
				}
				if test.stream == 0 {
					return
				}
				streams := report.GetImportStreams()
				if report.GetAccountId() != "42" || len(streams) != 2 || streams[0].GetAvailability() != test.stream || streams[1].GetAvailability() != test.stream {
					t.Errorf("report = %v", report)
				}
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	client := &http.Client{Transport: transport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer example-service-key" {
			t.Errorf("the saved key was not used")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"portalId":42}`)), Request: req}, nil
	})}
	registry := executor.NewRegistry()
	if err := registry.Register(hubspot.New(client)); err != nil {
		t.Fatal(err)
	}
	integrationstest.SettingsVersions(t, registry, hubspot.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: hubspot.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			if err != nil || report.GetAccess() != v1.CheckState_CHECK_STATE_AVAILABLE {
				t.Fatalf("check returned %v, %v", report, err)
			}
		})
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAPageWithoutItsList(t *testing.T) {
	each(t, account{contactsPath: says(200, `{}`)}, func(t *testing.T, executor integrations.Executor) {
		page := read(t, executor, nil)
		if page.GetIssue().GetKind() != v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE || page.GetComplete() {
			t.Errorf("page = %v", page)
		}
	})
	each(t, account{contactsPath: says(200, `{"results":[]}`)}, func(t *testing.T, executor integrations.Executor) {
		if page := read(t, executor, nil); page.GetIssue() != nil || !page.GetComplete() {
			t.Errorf("an empty list: %v", page)
		}
	})
}
