package bitrix24_test

import (
	"errors"
	"fmt"
	"io"
	"maps"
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
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/bitrix24"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	code             = "examplecode12345"
	applicationToken = "an-application-token-of-32-chars"
	host             = "example.bitrix24.com"
)

// The methods the adapter calls.
const (
	listContacts  = "crm.contact.list"
	contactFields = "crm.contact.fields"
	getContact    = "crm.contact.get"
	getDeal       = "crm.deal.get"
	listStages    = "crm.stagehistory.list"
	listStatuses  = "crm.status.list"
	getCategory   = "crm.category.get"
)

var credentials = map[string]string{"webhookUrl": "https://example.bitrix24.com/rest/1/" + code + "/"}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

type reply struct {
	status int
	body   string
}

func result(value any) reply {
	return reply{http.StatusOK, jsontest.Of(object{"result": value, "time": object{}})}
}

func refused(status int, code, description string) reply {
	return reply{status, jsontest.Of(object{"error": code, "error_description": description})}
}

var (
	denied  = refused(http.StatusBadRequest, "", "Access denied.")
	tooFast = refused(http.StatusServiceUnavailable, "QUERY_LIMIT_EXCEEDED", "Too many requests")
)

// portal answers the methods of one account and keeps what it was sent.
type portal struct {
	replies map[string]reply
	sent    []string
	bodies  map[string]string
	down    bool
}

func (p *portal) RoundTrip(req *http.Request) (*http.Response, error) {
	method, found := strings.CutPrefix(req.URL.Path, "/rest/1/"+code+"/")
	if req.URL.Scheme != "https" || req.URL.Host != host || !found || req.Method != http.MethodPost {
		p.sent = append(p.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	method = strings.TrimSuffix(method, ".json")
	body, _ := io.ReadAll(req.Body)
	p.sent = append(p.sent, method)
	if p.bodies == nil {
		p.bodies = map[string]string{}
	}
	p.bodies[method] = string(body)
	if p.down {
		return nil, errors.New("connection reset")
	}
	answer, known := p.replies[method]
	if !known {
		answer = refused(http.StatusNotFound, "ERROR_METHOD_NOT_FOUND", "Method not found!")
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
			require.NoError(t, registry.Register(bitrix24.New(&http.Client{Transport: p})))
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
	require.NoError(t, err)
	return report
}

func TestARefusedConnection(t *testing.T) {
	unavailable, unknown := v1.CheckState_CHECK_STATE_UNAVAILABLE, v1.CheckState_CHECK_STATE_UNKNOWN
	for name, test := range map[string]struct {
		reply  reply
		access v1.CheckState
		issue  v1.IssueKind
	}{
		"a wrong code":                 {refused(401, "INVALID_CREDENTIALS", "Invalid request credentials"), unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"without crm":                  {refused(401, "insufficient_scope", "higher privileges"), unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"without rights":               {denied, unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"a user without access":        {refused(401, "user_access_error", "The user does not have access"), unavailable, v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED},
		"without the API":              {refused(401, "ACCESS_DENIED", "REST is available only by subscription"), unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"not in the plan":              {refused(403, "FEATURE_NOT_AVAILABLE_ON_CURRENT_PLAN", "Not available"), unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"without the method":           {refused(404, "ERROR_METHOD_NOT_FOUND", "Method not found!"), unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"overloaded":                   {refused(401, "OVERLOAD_LIMIT", "REST API is blocked due to overload"), unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"moved":                        {reply{301, ``}, unavailable, v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED},
		"too fast":                     {tooFast, unknown, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"blocked method":               {refused(429, "OPERATION_TIME_LIMIT", "blocked"), unknown, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"blocked by its code alone":    {refused(503, "OPERATION_TIME_LIMIT", "blocked"), unknown, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"unauthorized, in these words": {refused(401, "", "Access denied."), unavailable, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
		"throttled, in these words":    {refused(429, "", "Access denied."), unknown, v1.IssueKind_ISSUE_KIND_THROTTLED},
		"another refusal":              {refused(400, "ERROR_ARGUMENT", "Wrong argument"), unknown, v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED},
		"an error beside the result":   {reply{200, `{"result":[],"error":"INTERNAL_SERVER_ERROR"}`}, unknown, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{listContacts: test.reply, listStages: stages()}, func(t *testing.T, executor integrations.Executor, p *portal) {
				want := &v1.CheckConnectionResponse{Access: test.access, Issue: &v1.Issue{Kind: test.issue}}
				assert.Empty(t, cmp.Diff(want, check(t, executor, credentials), protocmp.Transform()))
				assert.Equal(t, []string{listContacts}, p.sent)
			})
		})
	}
}

func TestANullResultProvesNoAccess(t *testing.T) {
	each(t, map[string]reply{listContacts: result(nil), listStages: stages()}, func(t *testing.T, executor integrations.Executor, p *portal) {
		_, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Access: integrations.ByCredentials(credentials)},
		})
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, []string{listContacts}, p.sent)
	})
}

func TestTheCheckSaysWhetherWonDealsCanBeTold(t *testing.T) {
	for name, test := range map[string]struct {
		history reply
		state   v1.CheckState
	}{
		"told":     {stages(), v1.CheckState_CHECK_STATE_AVAILABLE},
		"refused":  {denied, v1.CheckState_CHECK_STATE_UNAVAILABLE},
		"too fast": {tooFast, v1.CheckState_CHECK_STATE_UNKNOWN},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{listContacts: result(list{}), listStages: test.history}, func(t *testing.T, executor integrations.Executor, p *portal) {
				want := &v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: host,
					Permissions:   []*v1.PermissionCheck{{Permission: v1.Permission_PERMISSION_WON_DEALS_READ, Availability: test.state}},
					ImportStreams: []*v1.ResourceAccess{{Id: "contacts", Availability: v1.CheckState_CHECK_STATE_AVAILABLE}},
				}
				assert.Empty(t, cmp.Diff(want, check(t, executor, credentials), protocmp.Transform()))
				assert.Equal(t, []string{listContacts, listStages}, p.sent)
			})
		})
	}
}

func TestTheHostOfAWebhookIsReadInAnyCase(t *testing.T) {
	each(t, map[string]reply{listContacts: result(list{})}, func(t *testing.T, executor integrations.Executor, _ *portal) {
		report := check(t, executor, map[string]string{"webhookUrl": " HTTPS://Example.Bitrix24.com/rest/1/" + code + " "})
		assert.Equal(t, host, report.GetAccountId())
	})
}

func TestOnlyACloudWebhookIsCalled(t *testing.T) {
	for name, address := range map[string]string{
		"no address":        "",
		"plain HTTP":        "http://example.bitrix24.com/rest/1/" + code + "/",
		"another site":      "https://example.com/rest/1/" + code + "/",
		"a longer host":     "https://example.bitrix24.com.example.com/rest/1/" + code + "/",
		"a user":            "https://example.bitrix24.com@example.com/rest/1/" + code + "/",
		"a port":            "https://example.bitrix24.com:8443/rest/1/" + code + "/",
		"a method":          "https://example.bitrix24.com/rest/1/" + code + "/profile.json",
		"a query":           "https://example.bitrix24.com/rest/1/" + code + "?x=1",
		"not to be read at": "https://example.bitrix24.com/rest/1/" + code + "/%zz",
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, p *portal) {
				want := &v1.CheckConnectionResponse{
					Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS},
				}
				assert.Empty(t, cmp.Diff(want, check(t, executor, map[string]string{"webhookUrl": address}), protocmp.Transform()))
				assert.Empty(t, p.sent)
			})
		})
	}
}

func TestATransportErrorKeepsTheSecret(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, p *portal) {
		p.down = true
		report := check(t, executor, credentials)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, report.GetIssue().GetKind())
		assert.NotContains(t, fmt.Sprint(report), code)
		assert.Equal(t, []string{listContacts}, p.sent)
	})
}

func importRequest(account, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, StreamId: "contacts", SyncMode: "all",
		Checkpoint: []byte(checkpoint), Window: window,
	}
}

func read(t *testing.T, executor integrations.Executor, account, checkpoint string, window *v1.ImportReadWindow) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), importRequest(account, checkpoint, window))
	require.NoError(t, err)
	return page
}

// listing is the request for the contacts that pass the filter.
func listing(filter object) string {
	return jsontest.Of(object{
		"order": object{"ID": "ASC"}, "filter": filter, "start": -1,
		"select": list{"ID", "NAME", "LAST_NAME", "EMAIL", "PHONE", "ASSIGNED_BY_ID", "SOURCE_ID", "TYPE_ID", "UF_*"},
	})
}

func imported(customer *v1.Customer) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}}
}

func TestContactsAreReadWithTheirFields(t *testing.T) {
	each(t, map[string]reply{
		contactFields: {http.StatusOK, `{"result":{"ID":{"type":"integer"},
			"UF_CRM_1689930044129":{"type":"enumeration","listLabel":"Lead source","items":[{"ID":"3211","VALUE":"Fair"},{"ID":"3213","VALUE":"Site"}]},
			"UF_CRM_1689930055555":{"type":"boolean","listLabel":"VIP"},
			"UF_CRM_1689930066666":{"type":"double","listLabel":"Бюджет"},
			"UF_CRM_1689930077777":{"type":"file","listLabel":"Scan"}}}`},
		listContacts: {http.StatusOK, `{"result":[{"ID":"7","NAME":"Ada","LAST_NAME":"Lovelace","ASSIGNED_BY_ID":"3","SOURCE_ID":"WEB","TYPE_ID":null,
			"EMAIL":[{"VALUE":"ada@example.com","VALUE_TYPE":"WORK"},{"VALUE":"two@example.com"}],
			"PHONE":[{"VALUE":"ext. 12"},{"VALUE":"+44 20 7946 0958"}],
			"UF_CRM_1689930044129":["3211","9","3213"],"UF_CRM_1689930055555":"1","UF_CRM_1689930066666":1200.5,"UF_CRM_1689930077777":{"id":4}},
			{"ID":"9","NAME":"Grace","PHONE":[{"VALUE":"8 (900) 000-00-00"}],"UF_CRM_1689930044129":false,"UF_CRM_1689930055555":true},
			{"ID":"11","UF_CRM_1689930055555":"0","UF_CRM_1689930066666":"70.25","UF_CRM_1689930077777":"scan.pdf","UF_CRM_1689930099999":"not described"},
			{"ID":"12","UF_CRM_1689930055555":"Y","UF_CRM_1689930066666":"about 70"}]}`},
	}, func(t *testing.T, executor integrations.Executor, p *portal) {
		// None has an email subscription: Bitrix24 records no consent.
		want := &v1.ReadImportPageResponse{Complete: true, Operations: []*v1.ImportOperation{
			imported(&v1.Customer{
				ExternalId: "7", Email: "ada@example.com", Phone: "+442079460958", FirstName: "Ada", LastName: "Lovelace",
				Properties: map[string]*structpb.Value{
					"custom.owner_id": structpb.NewStringValue("3"), "custom.source": structpb.NewStringValue("WEB"),
					"custom.lead_source_044129": structpb.NewStringValue("Fair, Site"),
					"custom.vip_055555":         structpb.NewBoolValue(true), "custom.field_066666": structpb.NewNumberValue(1200.5),
				},
			}),
			// The phone was typed without its plus, and an empty field of several values comes as false.
			imported(&v1.Customer{ExternalId: "9", Phone: "+79000000000", FirstName: "Grace", Properties: map[string]*structpb.Value{
				"custom.vip_055555": structpb.NewBoolValue(true),
			}}),
			imported(&v1.Customer{ExternalId: "11", Properties: map[string]*structpb.Value{
				"custom.vip_055555": structpb.NewBoolValue(false), "custom.field_066666": structpb.NewNumberValue(70.25),
			}}),
			imported(&v1.Customer{ExternalId: "12", Properties: map[string]*structpb.Value{
				"custom.vip_055555": structpb.NewBoolValue(true), "custom.field_066666": structpb.NewStringValue("about 70"),
			}}),
		}}
		assert.Empty(t, cmp.Diff(want, read(t, executor, host, "", nil), protocmp.Transform()))
		assert.Equal(t, []string{listContacts, contactFields}, p.sent)
		jsontest.Same(t, []byte(p.bodies[listContacts]), listing(object{">ID": 0}))
	})
}

func TestALongValueIsLeftOut(t *testing.T) {
	longest := strings.Repeat("a", 512)
	row := func(id, source, note string) object {
		return object{"ID": id, "SOURCE_ID": source, "UF_CRM_1689930088888": note}
	}
	each(t, map[string]reply{
		contactFields: result(object{"UF_CRM_1689930088888": object{"type": "string", "listLabel": "Note"}}),
		listContacts:  result(list{row("1", longest, longest+"a"), row("2", longest+"a", longest)}),
	}, func(t *testing.T, executor integrations.Executor, _ *portal) {
		want := &v1.ReadImportPageResponse{Complete: true, Operations: []*v1.ImportOperation{
			imported(&v1.Customer{ExternalId: "1", Properties: map[string]*structpb.Value{"custom.source": structpb.NewStringValue(longest)}}),
			imported(&v1.Customer{ExternalId: "2", Properties: map[string]*structpb.Value{"custom.note_088888": structpb.NewStringValue(longest)}}),
		}}
		assert.Empty(t, cmp.Diff(want, read(t, executor, host, "", nil), protocmp.Transform()))
	})
}

// fullPage is a page of the contacts from 101 to 150.
func fullPage() map[string]reply {
	rows := lo.Times(50, func(i int) object { return object{"ID": strconv.Itoa(101 + i)} })
	return map[string]reply{contactFields: result(object{}), listContacts: result(rows)}
}

func TestAFullPageGoesOnFromItsLastContact(t *testing.T) {
	each(t, fullPage(), func(t *testing.T, executor integrations.Executor, p *portal) {
		want := &v1.ReadImportPageResponse{Checkpoint: []byte("150"), Operations: lo.Times(50, func(i int) *v1.ImportOperation {
			return imported(&v1.Customer{ExternalId: strconv.Itoa(101 + i)})
		})}
		page := read(t, executor, host, "100", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00.7Z", UpdatedUntil: "2026-12-01T11:00:00.2Z"})
		assert.Empty(t, cmp.Diff(want, page, protocmp.Transform()))
		jsontest.Same(t, []byte(p.bodies[listContacts]), listing(object{
			">ID": 100, ">=DATE_MODIFY": "2026-12-01T10:00:00+00:00", "<DATE_MODIFY": "2026-12-01T11:00:01+00:00",
		}))
	})
}

// A list that does not move past the checkpoint would be read for ever.
func TestAListBehindTheCheckpointFailsThePage(t *testing.T) {
	for name, checkpoint := range map[string]string{"behind": "500", "at it": "101"} {
		t.Run(name, func(t *testing.T) {
			each(t, fullPage(), func(t *testing.T, executor integrations.Executor, p *portal) {
				_, err := executor.ReadImportPage(t.Context(), importRequest(host, checkpoint, nil))
				// The executor keeps the adapter's own error to itself.
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, []string{listContacts, contactFields}, p.sent)
			})
		})
	}
}

func TestAnImportIsRefused(t *testing.T) {
	const (
		throttled   = v1.IssueKind_ISSUE_KIND_THROTTLED
		invalid     = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
		unsupported = v1.IssueKind_ISSUE_KIND_UNSUPPORTED
	)
	full := fullPage()
	for name, test := range map[string]struct {
		replies             map[string]reply
		account, checkpoint string
		window              *v1.ImportReadWindow
		want                v1.IssueKind
		sent                []string
	}{
		"throttled": {map[string]reply{listContacts: tooFast}, host, "", nil, throttled, []string{listContacts}},
		// Without what describes them the fields of the contacts would be lost.
		"fields throttled":             {map[string]reply{listContacts: full[listContacts], contactFields: tooFast}, host, "", nil, throttled, []string{listContacts, contactFields}},
		"another account":              {full, "other.bitrix24.com", "", nil, invalid, nil},
		"a checkpoint that is no id":   {full, host, "x", nil, unsupported, nil},
		"a checkpoint before every id": {full, host, "0", nil, unsupported, nil},
		"changes without a start":      {full, host, "", &v1.ImportReadWindow{UpdatedUntil: "2026-12-01T11:00:00Z"}, unsupported, nil},
		"changes without an end":       {full, host, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z"}, unsupported, nil},
		"changes of no time":           {full, host, "", &v1.ImportReadWindow{UpdatedFrom: "2026-12-01T10:00:00Z", UpdatedUntil: "2026-12-01T10:00:00Z"}, unsupported, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.replies, func(t *testing.T, executor integrations.Executor, p *portal) {
				want := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: test.want}}
				assert.Empty(t, cmp.Diff(want, read(t, executor, test.account, test.checkpoint, test.window), protocmp.Transform()))
				assert.Equal(t, test.sent, p.sent)
			})
		})
	}
}

// eventTime is 2026-12-01T10:00:00Z.
const eventTime = 1796119200

// formOf is the form of an event about the deal that left Bitrix24's queue at a time.
func formOf(name, token, id string, at int64) url.Values {
	return url.Values{
		"event": {name}, "data[FIELDS][ID]": {id}, "ts": {strconv.FormatInt(at, 10)}, "auth[application_token]": {token}, "auth[domain]": {host},
	}
}

func event(name, token, id string) string { return formOf(name, token, id, eventTime).Encode() }

// edited is an edit of the deal told at a time.
func edited(at time.Time) string {
	return formOf("ONCRMDEALUPDATE", applicationToken, "12", at.Unix()).Encode()
}

func callback(body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook",
		Body: []byte(body), Settings: map[string]string{"applicationToken": applicationToken},
		Headers: []*v1.CallbackHeader{{Name: "Content-Type", Values: [][]byte{[]byte("application/x-www-form-urlencoded")}}},
	}
}

func deliver(t *testing.T, executor integrations.Executor, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), callback(body))
	require.NoError(t, err)
	return response
}

func TestADeliveryIsCheckedByItsToken(t *testing.T) {
	const (
		verified    = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
		unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		unsupported = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	)
	for name, test := range map[string]struct {
		body           string
		outcome        v1.CallbackOutcome
		kind, delivery string
	}{
		"added":         {event("ONCRMDEALADD", applicationToken, "12"), verified, "created", "12:created:1796119200"},
		"edited":        {event("ONCRMDEALUPDATE", applicationToken, "12"), verified, "updated", "12:updated:1796119200"},
		"in lower case": {event("onCrmDealAdd", applicationToken, "12"), verified, "created", "12:created:1796119200"},
		"from an app":   {event("ONCRMDEALMOVETOCATEGORY", applicationToken, "12"), unsupported, "", ""},
		"deleted":       {event("ONCRMDEALDELETE", applicationToken, "12"), unsupported, "", ""},
		"a wrong token": {event("ONCRMDEALADD", "guess", "12"), unauthentic, "", ""},
		// The token is right, and the rest of the body cannot be read.
		"not a form":       {event("ONCRMDEALADD", applicationToken, "12") + "&%zz", unauthentic, "", ""},
		"no event":         {event("", applicationToken, "12"), malformed, "", ""},
		"not an id":        {event("ONCRMDEALADD", applicationToken, "x"), malformed, "", ""},
		"an id of nothing": {event("ONCRMDEALADD", applicationToken, "0"), malformed, "", ""},
		"at no time":       {formOf("ONCRMDEALADD", applicationToken, "12", 0).Encode(), malformed, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, p *portal) {
				response := deliver(t, executor, test.body)
				assert.Equal(t, test.outcome, response.GetOutcome())
				var want []*v1.NotificationReference
				if test.kind != "" {
					want = append(want, &v1.NotificationReference{Kind: test.kind, Id: "12", DeliveryId: test.delivery})
				}
				references := response.GetBusinessEvents().GetNotificationReferences()
				assert.Empty(t, cmp.Diff(want, references, protocmp.Transform(), protocmp.IgnoreFields(&v1.NotificationReference{}, "facts")))
				assert.Empty(t, p.sent)
			})
		})
	}
}

func TestADeliveryThatIsNotPostedIsMalformed(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *portal) {
		req := callback(event("ONCRMDEALADD", applicationToken, "12"))
		req.Method = http.MethodGet
		response, err := executor.VerifyCallback(t.Context(), req)
		require.NoError(t, err)
		want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
		assert.Empty(t, cmp.Diff(want, response, protocmp.Transform()))
	})
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"applicationToken": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *portal) {
				// An empty token is the one that equals it.
				req := callback(event("ONCRMDEALADD", "", "12"))
				req.Settings = settings
				response, err := executor.VerifyCallback(t.Context(), req)
				require.NoError(t, err)
				assert.Equal(t, v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC, response.GetOutcome())
				assert.Nil(t, response.GetBusinessEvents())
			})
		})
	}
}

// tryResolve delivers a body and resolves what it refers to.
func tryResolve(t *testing.T, executor integrations.Executor, account, body string) (*v1.ResolveNotificationResponse, error) {
	t.Helper()
	references := deliver(t, executor, body).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	return executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: references[0],
	})
}

func resolve(t *testing.T, executor integrations.Executor, account, body string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := tryResolve(t, executor, account, body)
	require.NoError(t, err)
	return response
}

const (
	added     = "2026-11-01T10:00:00+00:00"
	justMoved = "2026-12-01T12:59:58+03:00"
)

// movedAt is justMoved.
var movedAt = time.Date(2026, time.December, 1, 9, 59, 58, 0, time.UTC)

func deal(semantics, moved, person string) object {
	return object{
		"ID": "12", "TITLE": "Secret plan", "CONTACT_ID": person, "STAGE_ID": "C2:WON", "CATEGORY_ID": "2",
		"STAGE_SEMANTIC_ID": semantics, "OPPORTUNITY": "300.50", "CURRENCY_ID": "EUR", "DATE_CREATE": added, "MOVED_TIME": moved,
	}
}

func account(found reply) map[string]reply {
	return map[string]reply{
		getDeal:      found,
		getContact:   {http.StatusOK, `{"result":{"ID":"7","NAME":"Ada","EMAIL":[{"VALUE":"ada@example.com"}]}}`},
		listStatuses: {http.StatusOK, `{"result":[{"NAME":"Contract"}]}`},
		getCategory:  {http.StatusOK, `{"result":{"category":{"name":"Sales"}}}`},
	}
}

// skipped is an answer that records nothing, and why.
func skipped(reason string) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{
		Items: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}},
	}}}
}

const unmoved = "the deal's stage did not change"

func TestADealEventIsAboutItsContact(t *testing.T) {
	addedAt, moveID := time.Date(2026, time.November, 1, 10, 0, 0, 0, time.UTC), "12:C2:WON:2026-12-01T09:59:58Z"
	for name, test := range map[string]struct {
		semantics, moved, event string
		action, message         string
		at                      time.Time
	}{
		"added":       {"P", added, "ONCRMDEALADD", "Deal Created", "12:created", addedAt},
		"added a won": {"S", added, "ONCRMDEALADD", "Deal Created", "12:created", addedAt},
		"stage":       {"P", justMoved, "ONCRMDEALUPDATE", "Deal Stage Changed", moveID, movedAt},
		"won":         {"S", justMoved, "ONCRMDEALUPDATE", "Deal Won", moveID, movedAt},
		"lost":        {"F", justMoved, "ONCRMDEALUPDATE", "Deal Lost", moveID, movedAt},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, account(result(deal(test.semantics, test.moved, "7"))), func(t *testing.T, executor integrations.Executor, p *portal) {
				items := resolve(t, executor, host, event(test.event, applicationToken, "12")).GetOperations().GetItems()
				require.Len(t, items, 2)
				for _, item := range items {
					assert.Empty(t, item.GetUserId())
					assert.Equal(t, test.message, item.GetMessageId())
					assert.Equal(t, test.at, item.GetOccurredAt().AsTime())
				}
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), `{"email":"ada@example.com","firstName":"Ada"}`)
				assert.Equal(t, test.action, items[1].GetTrack().GetAction())
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), `{"currency":"EUR","dealId":"12","pipeline":"Sales","stage":"Contract","value":300.5}`)
				jsontest.Same(t, []byte(p.bodies[getDeal]), `{"id":12}`)
				jsontest.Same(t, []byte(p.bodies[getContact]), `{"id":7}`)
				jsontest.Same(t, []byte(p.bodies[listStatuses]), `{"filter":{"ENTITY_ID":"DEAL_STAGE_2","STATUS_ID":"C2:WON"}}`)
				jsontest.Same(t, []byte(p.bodies[getCategory]), `{"entityTypeId":2,"id":2}`)
			})
		})
	}
}

func TestADealWithoutSomeOfItsDetails(t *testing.T) {
	whole := object{"currency": "EUR", "dealId": "12", "pipeline": "Sales", "stage": "Contract", "value": 300.5}
	lacks := func(names ...string) string {
		properties := maps.Clone(whole)
		for _, name := range names {
			delete(properties, name)
		}
		return jsontest.Of(properties)
	}
	for name, test := range map[string]struct {
		amount, currency string
		stages, category reply
		properties       string
	}{
		"no amount":        {"", "EUR", result(list{object{"NAME": "Contract"}}), result(object{"category": object{"name": "Sales"}}), lacks("value")},
		"not a number":     {"NaN", "EUR", result(list{object{"NAME": "Contract"}}), result(object{"category": object{"name": "Sales"}}), lacks("value")},
		"without an end":   {"Inf", "EUR", result(list{object{"NAME": "Contract"}}), result(object{"category": object{"name": "Sales"}}), lacks("value")},
		"no currency":      {"300.50", "", result(list{object{"NAME": "Contract"}}), result(object{"category": object{"name": "Sales"}}), lacks("currency")},
		"no such stage":    {"300.50", "EUR", result(list{}), result(object{"category": object{"name": "Sales"}}), lacks("stage")},
		"no such pipeline": {"300.50", "EUR", result(list{object{"NAME": "Contract"}}), denied, lacks("pipeline")},
	} {
		t.Run(name, func(t *testing.T) {
			found := deal("P", added, "7")
			found["OPPORTUNITY"], found["CURRENCY_ID"] = test.amount, test.currency
			replies := account(result(found))
			replies[listStatuses], replies[getCategory] = test.stages, test.category
			each(t, replies, func(t *testing.T, executor integrations.Executor, _ *portal) {
				items := resolve(t, executor, host, event("ONCRMDEALADD", applicationToken, "12")).GetOperations().GetItems()
				require.Len(t, items, 2)
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), test.properties)
			})
		})
	}
}

// Without the time a deal was added the event tells it, and no move of its can be told from its adding.
func TestADealWithoutTheTimeItWasAdded(t *testing.T) {
	found := deal("P", justMoved, "7")
	found["DATE_CREATE"] = ""
	replies := account(result(found))
	replies[listStages] = stages(stageRecord("P", movedAt))
	each(t, replies, func(t *testing.T, executor integrations.Executor, _ *portal) {
		items := resolve(t, executor, host, event("ONCRMDEALADD", applicationToken, "12")).GetOperations().GetItems()
		require.Len(t, items, 2)
		assert.Equal(t, int64(eventTime), items[1].GetOccurredAt().GetSeconds())
		assert.Empty(t, cmp.Diff(skipped(unmoved), resolve(t, executor, host, edited(movedAt)), protocmp.Transform()))
	})
}

func TestADealThatCannotBeTrustedFailsTheEvent(t *testing.T) {
	for name, test := range map[string]struct {
		field, value string
		sent         []string
	}{
		"another deal":            {"ID", "13", []string{getDeal}},
		"a pipeline of no number": {"CATEGORY_ID", "x", []string{getDeal, getContact}},
		"a pipeline below zero":   {"CATEGORY_ID", "-1", []string{getDeal, getContact}},
	} {
		t.Run(name, func(t *testing.T) {
			found := deal("P", added, "7")
			found[test.field] = test.value
			each(t, account(result(found)), func(t *testing.T, executor integrations.Executor, p *portal) {
				_, err := tryResolve(t, executor, host, event("ONCRMDEALADD", applicationToken, "12"))
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, test.sent, p.sent)
			})
		})
	}
}

// The stages of the general pipeline are a directory of their own, and names that are refused are left out.
func TestADealOfTheGeneralPipeline(t *testing.T) {
	found := deal("P", justMoved, "7")
	found["CATEGORY_ID"], found["STAGE_ID"] = "0", "NEW"
	for name, test := range map[string]struct {
		names      reply
		properties string
	}{
		"named":       {result(list{object{"NAME": "New"}}), `{"currency":"EUR","dealId":"12","pipeline":"Sales","stage":"New","value":300.5}`},
		"not allowed": {denied, `{"currency":"EUR","dealId":"12","pipeline":"Sales","value":300.5}`},
	} {
		t.Run(name, func(t *testing.T) {
			replies := account(result(found))
			replies[listStatuses] = test.names
			each(t, replies, func(t *testing.T, executor integrations.Executor, p *portal) {
				items := resolve(t, executor, host, edited(movedAt)).GetOperations().GetItems()
				require.Len(t, items, 2)
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), test.properties)
				jsontest.Same(t, []byte(p.bodies[listStatuses]), `{"filter":{"ENTITY_ID":"DEAL_STAGE","STATUS_ID":"NEW"}}`)
				jsontest.Same(t, []byte(p.bodies[getCategory]), `{"entityTypeId":2,"id":0}`)
			})
		})
	}
}

func TestADealThatCannotBeRead(t *testing.T) {
	ignored := func(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
	}
	const (
		notFound     = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND
		accessDenied = v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED
	)
	missing := refused(http.StatusBadRequest, "", "Not found")
	won := result(deal("S", justMoved, "7"))
	// with is the account of the won deal with another answer to a method.
	with := func(method string, answer reply) map[string]reply {
		replies := account(won)
		replies[method] = answer
		return replies
	}
	atDeal, atContact := []string{getDeal}, []string{getDeal, listStages, getContact}
	for name, test := range map[string]struct {
		account string
		replies map[string]reply
		want    *v1.ResolveNotificationResponse
		sent    []string
	}{
		"gone":               {host, account(missing), ignored(notFound), atDeal},
		"gone by its code":   {host, account(refused(http.StatusBadRequest, "NOT_FOUND", "")), ignored(notFound), atDeal},
		"out of sight":       {host, account(denied), ignored(accessDenied), atDeal},
		"down, not gone":     {host, account(refused(http.StatusInternalServerError, "NOT_FOUND", "")), waits(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE), atDeal},
		"without crm":        {host, account(refused(http.StatusUnauthorized, "insufficient_scope", "")), waits(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED), atDeal},
		"another refusal":    {host, account(refused(http.StatusBadRequest, "ERROR_ARGUMENT", "")), waits(v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED), atDeal},
		"edited, then moved": {host, account(result(deal("P", "2026-12-01T10:00:05+00:00", "7"))), skipped(unmoved), atDeal},
		"too fast":           {host, account(tooFast), waits(v1.IssueKind_ISSUE_KIND_THROTTLED), atDeal},
		"another account":    {"other.bitrix24.com", account(won), waits(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS), nil},
		"never moved":        {host, account(result(deal("P", added, "7"))), skipped(unmoved), atDeal},
		"moved long ago":     {host, account(result(deal("S", "2026-11-20T10:00:00+00:00", "7"))), skipped(unmoved), atDeal},
		"no contact":         {host, account(result(deal("S", justMoved, "0"))), skipped("the deal has no contact"), []string{getDeal, listStages}},
		"its contact gone":   {host, with(getContact, missing), ignored(notFound), atContact},
		"no email":           {host, with(getContact, result(object{"ID": "7"})), skipped("the deal's contact has no email address"), atContact},
		"names fail": {host, with(listStatuses, reply{http.StatusInternalServerError, ``}), waits(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE),
			append(slices.Clone(atContact), listStatuses)},
		"the pipeline's name fails": {host, with(getCategory, tooFast), waits(v1.IssueKind_ISSUE_KIND_THROTTLED),
			append(slices.Clone(atContact), listStatuses, getCategory)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.replies, func(t *testing.T, executor integrations.Executor, p *portal) {
				response := resolve(t, executor, test.account, event("ONCRMDEALUPDATE", applicationToken, "12"))
				assert.Empty(t, cmp.Diff(test.want, response, protocmp.Transform()))
				assert.Equal(t, test.sent, p.sent)
			})
		})
	}
}

// waits is an answer that a later attempt may better.
func waits(kind v1.IssueKind) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: kind}}
}

// The app knows a delivery by its reference, so a later edit must not find the move again.
func TestOneMoveIsNotRecordedByLaterEdits(t *testing.T) {
	for after, recorded := range map[time.Duration]bool{
		-time.Minute: false, -time.Second: false, 0: true, 2 * time.Second: true, 10 * time.Second: true,
		11 * time.Second: false, 30 * time.Second: false, 30 * time.Minute: false,
	} {
		t.Run(after.String(), func(t *testing.T) {
			each(t, account(result(deal("S", justMoved, "7"))), func(t *testing.T, executor integrations.Executor, _ *portal) {
				response := resolve(t, executor, host, edited(movedAt.Add(after)))
				if !recorded {
					assert.Empty(t, cmp.Diff(skipped(unmoved), response, protocmp.Transform()))
					return
				}
				items := response.GetOperations().GetItems()
				require.Len(t, items, 2)
				assert.Equal(t, "Deal Won", items[1].GetTrack().GetAction())
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	p := &portal{replies: map[string]reply{listContacts: result(list{})}}
	require.NoError(t, registry.Register(bitrix24.New(&http.Client{Transport: p})))
	integrationstest.SettingsVersions(t, registry, bitrix24.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, host, report.GetAccountId())
		})
}

func TestAPageWithoutItsListIsNoEnd(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want *v1.ReadImportPageResponse
	}{
		"missing": {`{"time":{}}`, &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}},
		"empty":   {`{"result":[]}`, &v1.ReadImportPageResponse{Complete: true}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{listContacts: {http.StatusOK, test.body}}, func(t *testing.T, executor integrations.Executor, _ *portal) {
				assert.Empty(t, cmp.Diff(test.want, read(t, executor, host, "", nil), protocmp.Transform()))
			})
		})
	}
	for name, test := range map[string]struct {
		contacts, fields reply
		sent             []string
	}{
		"null": {result(nil), result(object{}), []string{listContacts}},
		// The contact would be imported without its own fields.
		"null fields":              {result(list{object{"ID": "1"}}), result(nil), []string{listContacts, contactFields}},
		"fields of another shape":  {result(list{object{"ID": "1"}}), result("x"), []string{listContacts, contactFields}},
		"a contact without its id": {result(list{object{"NAME": "Ada"}}), result(object{}), []string{listContacts, contactFields}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]reply{listContacts: test.contacts, contactFields: test.fields}, func(t *testing.T, executor integrations.Executor, p *portal) {
				_, err := executor.ReadImportPage(t.Context(), importRequest(host, "", nil))
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, test.sent, p.sent)
			})
		})
	}
}

// stages is the answer with the history of a deal, the latest stage first.
func stages(records ...any) reply {
	return result(object{"items": append(list{}, records...)})
}

func stageRecord(semantic string, at time.Time) object {
	return object{"ID": 1, "OWNER_ID": 12, "STAGE_SEMANTIC_ID": semantic, "CREATED_TIME": at.Format(time.RFC3339)}
}

func TestWonDeals(t *testing.T) {
	integrationstest.WonDeals(t, integrationstest.DealCRM{}, func(_ *testing.T, history integrationstest.DealHistory) integrationstest.DealReport {
		records := list{stageRecord("P", history.Moves[0].At.AddDate(0, 0, -1))}
		var semantic string
		moves := slices.Concat(history.Moves, history.Later)
		for _, move := range moves {
			semantic = "P"
			if move.Won {
				semantic = "S"
			}
			records = append(list{stageRecord(semantic, move.At)}, records...)
		}
		told, last, contact := history.Moves[len(history.Moves)-1].At.Add(time.Second), moves[len(moves)-1], "7"
		if history.Edited {
			told = told.Add(time.Hour)
		}
		category := "2"
		if last.Elsewhere {
			category = "3"
		}
		amount := history.Amount
		if amount == "" {
			amount = "0"
		}
		if !strings.Contains(amount, ".") {
			amount += ".00"
		}
		if history.Nobody {
			contact = "0"
		}
		replies := account(result(object{
			"ID": "12", "CONTACT_ID": contact, "STAGE_ID": "C" + category + ":X", "CATEGORY_ID": category, "STAGE_SEMANTIC_ID": semantic, "OPPORTUNITY": amount,
			"CURRENCY_ID": history.Currency, "DATE_CREATE": added, "MOVED_TIME": last.At.Format(time.RFC3339),
		}))
		replies[listStages] = stages(records...)
		return integrationstest.DealReport{
			Provider: bitrix24.New(&http.Client{Transport: &portal{replies: replies}}),
			Callback: callback(edited(told)),
			Resolve: &v1.ResolveNotificationRequest{
				Account: &v1.Account{ProviderId: bitrix24.ID, SettingsVersion: bitrix24.SettingsVersion, Id: host, Access: integrations.ByCredentials(credentials)},
			},
		}
	})
}

func TestWhatADealEventSaysOfWinning(t *testing.T) {
	const add, update = "ONCRMDEALADD", "ONCRMDEALUPDATE"
	addedAt, earlier := time.Date(2026, time.November, 1, 10, 0, 0, 0, time.UTC), movedAt.Add(-time.Hour)
	won := func(at time.Time) *v1.EventSourceTrack_DealWon {
		return &v1.EventSourceTrack_DealWon{DealWon: &v1.DealWon{ExternalId: "12", WonAt: timestamppb.New(at), Amount: "300.50", Currency: "EUR"}}
	}
	left := func(at time.Time) *v1.EventSourceTrack_DealLeftWon {
		return &v1.EventSourceTrack_DealLeftWon{DealLeftWon: &v1.DealLeftWon{ExternalId: "12", LeftAt: timestamppb.New(at)}}
	}
	const created, changed = "Deal Created", "Deal Stage Changed"
	for name, test := range map[string]struct {
		semantic, moved, event string
		history                reply
		want                   *v1.EventSourceTrack
	}{
		"added as won":              {"S", added, add, denied, &v1.EventSourceTrack{Action: created, Deal: won(addedAt)}},
		"added, won before read":    {"S", justMoved, add, denied, &v1.EventSourceTrack{Action: created}},
		"added open":                {"P", added, add, denied, &v1.EventSourceTrack{Action: created}},
		"added open, moved since":   {"P", justMoved, add, tooFast, &v1.EventSourceTrack{Action: created}},
		"added, its history cut":    {"S", justMoved, add, stages(stageRecord("S", movedAt), stageRecord("S", earlier)), &v1.EventSourceTrack{Action: created}},
		"added as won, a second on": {"S", justMoved, add, stages(stageRecord("S", movedAt), stageRecord("S", addedAt.Add(time.Second))), &v1.EventSourceTrack{Action: created, Deal: won(addedAt)}},
		"added as won, moved on":    {"S", justMoved, add, stages(stageRecord("S", movedAt), stageRecord("S", addedAt)), &v1.EventSourceTrack{Action: created, Deal: won(addedAt)}},
		"added open, then won":      {"S", justMoved, add, stages(stageRecord("S", movedAt), stageRecord("P", addedAt)), &v1.EventSourceTrack{Action: created}},
		"won since it was added":    {"S", justMoved, update, stages(stageRecord("S", movedAt), stageRecord("S", addedAt)), &v1.EventSourceTrack{Action: changed}},
		"lost":                      {"F", justMoved, update, stages(stageRecord("F", movedAt), stageRecord("S", earlier)), &v1.EventSourceTrack{Action: "Deal Lost", Deal: left(movedAt)}},
		"moved on since it left": {
			"P", justMoved, update, stages(stageRecord("P", movedAt), stageRecord("P", earlier), stageRecord("S", earlier.Add(-time.Hour))),
			&v1.EventSourceTrack{Action: changed, Deal: left(earlier)},
		},
		"won in another pipeline": {
			"S", justMoved, update, stages(stageRecord("S", movedAt), stageRecord("S", earlier), stageRecord("P", earlier.Add(-time.Hour))),
			&v1.EventSourceTrack{Action: changed},
		},
		"two records of one win": {
			"S", justMoved, update, stages(stageRecord("S", movedAt), stageRecord("S", movedAt), stageRecord("P", earlier)),
			&v1.EventSourceTrack{Action: "Deal Won", Deal: won(movedAt)},
		},
		"won, history unread":   {"S", justMoved, update, denied, &v1.EventSourceTrack{Action: "Deal Won"}},
		"moved, history unread": {"P", justMoved, update, denied, &v1.EventSourceTrack{Action: changed}},
	} {
		t.Run(name, func(t *testing.T) {
			replies := account(result(deal(test.semantic, test.moved, "7")))
			replies[listStages] = test.history
			each(t, replies, func(t *testing.T, executor integrations.Executor, _ *portal) {
				items := resolve(t, executor, host, event(test.event, applicationToken, "12")).GetOperations().GetItems()
				require.Len(t, items, 2)
				assert.Empty(t, cmp.Diff(test.want, items[1].GetTrack(), protocmp.Transform(), protocmp.IgnoreFields(&v1.EventSourceTrack{}, "properties_json")))
			})
		})
	}
}

// A deal is won and stays won, and its event is that of the winning only within the time of a move.
func TestWhichEditOfAWonDealIsItsWinning(t *testing.T) {
	addedAt, later := time.Date(2026, time.November, 1, 10, 0, 0, 0, time.UTC), movedAt.Add(time.Hour)
	before := stageRecord("P", movedAt.Add(-time.Hour))
	for name, test := range map[string]struct {
		told, last time.Time
		history    reply
		// action is empty for an edit that records nothing.
		action string
	}{
		"at the winning":              {movedAt, later, stages(stageRecord("S", later), stageRecord("S", movedAt), before), "Deal Won"},
		"as late as a move is told":   {movedAt.Add(10 * time.Second), later, stages(stageRecord("S", later), stageRecord("S", movedAt), before), "Deal Won"},
		"later":                       {movedAt.Add(11 * time.Second), later, stages(stageRecord("S", later), stageRecord("S", movedAt), before), ""},
		"before it":                   {movedAt, later, stages(stageRecord("S", later), before), ""},
		"of a deal added as won":      {addedAt.Add(time.Second), later, stages(stageRecord("S", later), stageRecord("S", addedAt)), ""},
		"the last move, late":         {movedAt.Add(10 * time.Second), movedAt, stages(stageRecord("S", movedAt), before), "Deal Won"},
		"moved at once, added as won": {addedAt.Add(6 * time.Second), addedAt.Add(5 * time.Second), stages(stageRecord("S", addedAt.Add(5*time.Second)), stageRecord("S", addedAt)), "Deal Stage Changed"},
	} {
		t.Run(name, func(t *testing.T) {
			replies := account(result(deal("S", test.last.Format(time.RFC3339), "7")))
			replies[listStages] = test.history
			each(t, replies, func(t *testing.T, executor integrations.Executor, _ *portal) {
				response := resolve(t, executor, host, edited(test.told))
				if test.action == "" {
					assert.Empty(t, cmp.Diff(skipped(unmoved), response, protocmp.Transform()))
					return
				}
				items := response.GetOperations().GetItems()
				require.Len(t, items, 2)
				assert.Equal(t, test.action, items[1].GetTrack().GetAction())
				assert.Equal(t, test.action == "Deal Won", items[1].GetTrack().GetDealWon() != nil)
			})
		})
	}
}

// A deal that never moved keeps the time it was added as the time of its move.
func TestAnEditRightAfterTheAddingIsNoMove(t *testing.T) {
	each(t, account(result(deal("P", added, "7"))), func(t *testing.T, executor integrations.Executor, p *portal) {
		response := resolve(t, executor, host, edited(time.Date(2026, time.November, 1, 10, 0, 2, 0, time.UTC)))
		assert.Empty(t, cmp.Diff(skipped(unmoved), response, protocmp.Transform()))
		assert.Equal(t, []string{getDeal}, p.sent)
	})
}

func TestADealEventWaitsForItsHistory(t *testing.T) {
	const throttled, unavailable = v1.IssueKind_ISSUE_KIND_THROTTLED, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	earlier := movedAt.Add(-time.Hour)
	for name, test := range map[string]struct {
		semantic string
		history  reply
		issue    v1.IssueKind
	}{
		"moved, too fast":    {"P", tooFast, throttled},
		"won, too fast":      {"S", tooFast, throttled},
		"won, down":          {"S", reply{http.StatusInternalServerError, ``}, unavailable},
		"won, not there":     {"S", stages(stageRecord("P", earlier)), unavailable},
		"won, nothing yet":   {"S", stages(), unavailable},
		"moved, nothing yet": {"P", stages(), unavailable},
		"left, not there":    {"P", stages(stageRecord("S", earlier)), unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			replies := account(result(deal(test.semantic, justMoved, "7")))
			replies[listStages] = test.history
			each(t, replies, func(t *testing.T, executor integrations.Executor, p *portal) {
				response := resolve(t, executor, host, event("ONCRMDEALUPDATE", applicationToken, "12"))
				assert.Empty(t, cmp.Diff(waits(test.issue), response, protocmp.Transform()))
				require.Equal(t, []string{getDeal, listStages}, p.sent)
				jsontest.Same(t, []byte(p.bodies[listStages]), `{"entityTypeId":2,"order":{"ID":"DESC"},"filter":{"OWNER_ID":12}}`)
			})
		})
	}
}

// A deal is won and an hour later moved to the won stage of another pipeline, while Bitrix24 tells the history or not.
func TestARefusedHistoryMakesNoWinningOfItsOwn(t *testing.T) {
	won := time.Date(2026, time.December, 1, 10, 0, 0, 0, time.UTC)
	moved := won.Add(time.Hour)
	atFirst := stages(stageRecord("S", won), stageRecord("P", won.Add(-time.Hour)))
	atLast := stages(stageRecord("S", moved), stageRecord("S", won), stageRecord("P", won.Add(-time.Hour)))
	each(t, nil, func(t *testing.T, executor integrations.Executor, p *portal) {
		winnings := map[string]int{}
		for _, step := range []struct {
			name        string
			event, last time.Time
			history     reply
			wins        int
		}{
			{"won, refused", won, won, denied, 0},
			{"won, told", won, won, atFirst, 1},
			{"won and moved since, refused", won, moved, denied, 0},
			{"won and moved since, told", won, moved, atLast, 1},
			{"moved, refused", moved, moved, denied, 0},
			{"moved, told", moved, moved, atLast, 0},
		} {
			p.replies = account(result(deal("S", step.last.Format(time.RFC3339), "7")))
			p.replies[listStages] = step.history
			items := resolve(t, executor, host, edited(step.event.Add(time.Second))).GetOperations().GetItems()
			assert.NotEmpty(t, items, step.name)
			wins := 0
			for _, item := range items {
				if told := item.GetTrack().GetDealWon(); told != nil {
					wins++
					winnings[item.GetMessageId()+" "+told.GetWonAt().AsTime().Format(time.RFC3339)]++
				}
			}
			assert.Equal(t, step.wins, wins, step.name)
		}
		assert.Equal(t, map[string]int{"12:won:2026-12-01T10:00:00Z 2026-12-01T10:00:00Z": 2}, winnings)
	})
}
