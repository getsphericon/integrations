package usedesk_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/usedesk"
	"github.com/google/go-cmp/cmp"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

const (
	apiToken      = "0123456789abcdef0123456789abcdef01234567"
	applicationID = "0e8f678d8327eb3292a28c8165957b282a1b2f8b"
	company       = "153561"
)

var credentials = map[string]string{"apiToken": apiToken}

// object and list are a JSON object and a JSON array.
type (
	object = map[string]any
	list   = []any
)

func refused(code int) string { return jsontest.Of(object{"code": code, "error": "refused"}) }

// desk answers the methods of one account and keeps the forms it was sent.
type desk struct {
	replies map[string]string
	// status is that of every answer, 200 when zero.
	status int
	sent   []string
	forms  map[string]url.Values
	down   bool
}

func (d *desk) RoundTrip(req *http.Request) (*http.Response, error) {
	var form url.Values
	if req.Body != nil {
		body, _ := io.ReadAll(req.Body)
		form, _ = url.ParseQuery(string(body))
	}
	if req.URL.Scheme != "https" || req.URL.Host != "api.usedesk.ru" || req.URL.RawQuery != "" || req.Method != http.MethodPost || form.Get("api_token") != apiToken {
		d.sent = append(d.sent, "unexpected "+req.Method+" "+req.URL.Host)
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
	}
	method := strings.TrimPrefix(req.URL.Path, "/")
	d.sent = append(d.sent, method)
	if d.forms == nil {
		d.forms = map[string]url.Values{}
	}
	d.forms[method] = form
	if d.down {
		return nil, errors.New("connection reset")
	}
	answer, known := d.replies[method]
	if !known {
		answer = refused(111)
	}
	status := http.StatusOK
	if d.status != 0 {
		status = d.status
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer)), Request: req}, nil
}

// each runs a test against the adapter embedded and over gRPC, with an account of its own.
func each(t *testing.T, replies map[string]string, run func(t *testing.T, executor integrations.Executor, d *desk)) {
	t.Helper()
	for _, mode := range []string{"embedded", "grpc"} {
		t.Run(mode, func(t *testing.T) {
			d := &desk{replies: replies}
			registry := executor.NewRegistry()
			require.NoError(t, registry.Register(usedesk.New(&http.Client{Transport: d})))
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

func check(t *testing.T, executor integrations.Executor) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion, Access: integrations.ByCredentials(credentials)},
	})
	require.NoError(t, err)
	return report
}

func TestConnectionCheck(t *testing.T) {
	connected := &v1.CheckConnectionResponse{
		Access: v1.CheckState_CHECK_STATE_AVAILABLE, AccountId: company,
		ImportStreams: []*v1.ResourceAccess{{Id: "clients", Availability: v1.CheckState_CHECK_STATE_AVAILABLE}},
	}
	unavailable := func(kind v1.IssueKind, code int32) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: kind, ErrorCode: code}}
	}
	unknown := func(kind v1.IssueKind, code int32) *v1.CheckConnectionResponse {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: kind, ErrorCode: code}}
	}
	for name, test := range map[string]struct {
		replies map[string]string
		want    *v1.CheckConnectionResponse
		sent    []string
	}{
		"by a client":     {map[string]string{"clients": listed, "client": ada}, connected, []string{"clients", "client"}},
		"by a group":      {map[string]string{"clients": `[]`, "groups": `[{"id":354,"company_id":"153561"}]`}, connected, []string{"clients", "groups"}},
		"an empty desk":   {map[string]string{"clients": `[]`, "groups": `[]`}, unavailable(v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED, 0), []string{"clients", "groups"}},
		"a wrong key":     {map[string]string{"clients": refused(112)}, unavailable(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 112), []string{"clients"}},
		"without access":  {map[string]string{"clients": refused(115)}, unavailable(v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED, 115), []string{"clients"}},
		"too fast":        {map[string]string{"clients": refused(121)}, unknown(v1.IssueKind_ISSUE_KIND_THROTTLED, 121), []string{"clients"}},
		"a server error":  {map[string]string{"clients": refused(111)}, unknown(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 111), []string{"clients"}},
		"a failed client": {map[string]string{"clients": listed, "client": refused(121)}, unknown(v1.IssueKind_ISSUE_KIND_THROTTLED, 121), []string{"clients", "client"}},
		"a failed group":  {map[string]string{"clients": `[]`, "groups": refused(121)}, unknown(v1.IssueKind_ISSUE_KIND_THROTTLED, 121), []string{"clients", "groups"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.replies, func(t *testing.T, executor integrations.Executor, d *desk) {
				assert.Empty(t, cmp.Diff(test.want, check(t, executor), protocmp.Transform()))
				assert.Equal(t, test.sent, d.sent)
			})
		})
	}
}

// Usedesk refuses with the status 200, so the code in the body of another is not read.
func TestACodeCountsOnlyInASuccess(t *testing.T) {
	each(t, map[string]string{"clients": refused(112)}, func(t *testing.T, executor integrations.Executor, d *desk) {
		d.status = http.StatusServiceUnavailable
		want := &v1.CheckConnectionResponse{
			Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
		}
		assert.Empty(t, cmp.Diff(want, check(t, executor), protocmp.Transform()))
	})
}

func TestADeskThatIsNotNamedFailsTheCheck(t *testing.T) {
	for name, test := range map[string]struct {
		replies map[string]string
		sent    []string
	}{
		"a client without an id":     {map[string]string{"clients": `[{"name":"Ada"}]`}, []string{"clients"}},
		"a client without a company": {map[string]string{"clients": listed, "client": `[{"client":{"id":2}}]`}, []string{"clients", "client"}},
		"a group without a company":  {map[string]string{"clients": `[]`, "groups": `[{"id":354,"company_id":0}]`}, []string{"clients", "groups"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, test.replies, func(t *testing.T, executor integrations.Executor, d *desk) {
				_, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
					Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion, Access: integrations.ByCredentials(credentials)},
				})
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, test.sent, d.sent)
			})
		})
	}
}

func TestWithoutAKeyNothingIsCalled(t *testing.T) {
	each(t, map[string]string{"clients": listed, "client": ada}, func(t *testing.T, executor integrations.Executor, d *desk) {
		report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
			Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion, Access: integrations.ByCredentials(map[string]string{"apiToken": ""})},
		})
		require.NoError(t, err)
		assert.Equal(t, v1.CheckState_CHECK_STATE_UNAVAILABLE, report.GetAccess())
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, report.GetIssue().GetKind())
		assert.Empty(t, d.sent)
	})
}

func TestARefusalCarriesItsCode(t *testing.T) {
	each(t, map[string]string{"clients": refused(121)}, func(t *testing.T, executor integrations.Executor, _ *desk) {
		want := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_THROTTLED, ErrorCode: 121}}
		assert.Empty(t, cmp.Diff(want, read(t, executor, ""), protocmp.Transform()))
	})
}

func TestATransportErrorKeepsTheKey(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, d *desk) {
		d.down = true
		report := check(t, executor)
		assert.Equal(t, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, report.GetIssue().GetKind())
		assert.NotContains(t, fmt.Sprint(report), apiToken)
		assert.Equal(t, []string{"clients"}, d.sent)
	})
}

func importRequest(checkpoint string) *v1.ReadImportPageRequest {
	return &v1.ReadImportPageRequest{
		Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion, Id: company, Access: integrations.ByCredentials(credentials)}, StreamId: "clients", SyncMode: "all",
		Checkpoint: []byte(checkpoint),
	}
}

func read(t *testing.T, executor integrations.Executor, checkpoint string) *v1.ReadImportPageResponse {
	t.Helper()
	page, err := executor.ReadImportPage(t.Context(), importRequest(checkpoint))
	require.NoError(t, err)
	return page
}

func imported(customer *v1.Customer) *v1.ImportOperation {
	return &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: customer}}
}

// form is what a method is asked with: the key and one field.
func form(name, value string) url.Values {
	return url.Values{"api_token": {apiToken}, name: {value}}
}

func TestClientsAreRead(t *testing.T) {
	each(t, map[string]string{"clients": `[
		{"id":2,"name":"Ada  King Lovelace","emails":"ada@example.com","phone":"79254697403","tickets":[1]},
		{"id":3,"name":"Grace","emails":null,"phone":"442079460958"},
		{"id":17,"name":"Nobody","emails":null,"phone":null,"tickets":[]}]`, "client": ada},
		func(t *testing.T, executor integrations.Executor, d *desk) {
			// Neither has an email subscription: Usedesk records no consent.
			want := &v1.ReadImportPageResponse{Complete: true, Operations: []*v1.ImportOperation{
				imported(&v1.Customer{ExternalId: "2", Email: "ada@example.com", Phone: "+79254697403", FirstName: "Ada", LastName: "King Lovelace"}),
				imported(&v1.Customer{ExternalId: "3", Phone: "442079460958", FirstName: "Grace"}),
				{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{ExternalId: "17", Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID}}},
			}}
			assert.Empty(t, cmp.Diff(want, read(t, executor, ""), protocmp.Transform()))
			assert.Equal(t, form("offset", "0"), d.forms["clients"])
		})
}

func TestAFullPageIsFollowedByTheNext(t *testing.T) {
	rows := list{}
	var customers []*v1.ImportOperation
	for id := 101; id <= 200; id++ {
		email := fmt.Sprintf("p%d@example.com", id)
		rows = append(rows, object{"id": id, "emails": email})
		customers = append(customers, imported(&v1.Customer{ExternalId: strconv.Itoa(id), Email: email}))
	}
	first := jsontest.Of(list{object{"client": object{"id": 101, "company_id": 153561}}})
	each(t, map[string]string{"clients": jsontest.Of(rows), "client": first}, func(t *testing.T, executor integrations.Executor, d *desk) {
		page := read(t, executor, `{"p":1,"f":"1"}`)
		assert.Nil(t, page.GetIssue())
		assert.False(t, page.GetComplete())
		assert.Empty(t, cmp.Diff(customers, page.GetOperations(), protocmp.Transform()))
		assert.Equal(t, form("offset", "1"), d.forms["clients"])
		// The same page again would be read for ever.
		_, err := executor.ReadImportPage(t.Context(), importRequest(string(page.GetCheckpoint())))
		// The executor keeps the adapter's own error to itself.
		require.ErrorContains(t, err, "failed")
		assert.Equal(t, form("offset", "2"), d.forms["clients"])
		assert.Equal(t, []string{"clients", "client", "clients", "client"}, d.sent)
	})
}

func TestACheckpointThatCannotBeReadIsUnsupported(t *testing.T) {
	for name, checkpoint := range map[string]string{"of another shape": "x", "without a page": `{"f":"1"}`} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]string{"clients": listed}, func(t *testing.T, executor integrations.Executor, d *desk) {
				want := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
				assert.Empty(t, cmp.Diff(want, read(t, executor, checkpoint), protocmp.Transform()))
				assert.Empty(t, d.sent)
			})
		})
	}
}

func TestAPageWithoutItsListIsNoEnd(t *testing.T) {
	lacking := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}}
	for name, test := range map[string]struct {
		body string
		want *v1.ReadImportPageResponse
	}{
		"missing": {`{}`, lacking},
		"null":    {`null`, lacking},
		"empty":   {`[]`, &v1.ReadImportPageResponse{Complete: true}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]string{"clients": test.body}, func(t *testing.T, executor integrations.Executor, _ *desk) {
				assert.Empty(t, cmp.Diff(test.want, read(t, executor, ""), protocmp.Transform()))
			})
		})
	}
}

// The list names no account, so the first client of each page is asked whose it is.
func TestClientsOfAnotherAccountAreNotRead(t *testing.T) {
	other := jsontest.Edit(t, ada, jsontest.Replace("/0/client/company_id", 999))
	each(t, map[string]string{"clients": listed, "client": other}, func(t *testing.T, executor integrations.Executor, d *desk) {
		want := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}
		assert.Empty(t, cmp.Diff(want, read(t, executor, ""), protocmp.Transform()))
		assert.Equal(t, []string{"clients", "client"}, d.sent)
		assert.Equal(t, form("client_id", "2"), d.forms["client"])
	})
}

func TestAPageWhoseAccountIsNotToldIsReadAgain(t *testing.T) {
	for name, test := range map[string]struct {
		code int32
		want v1.IssueKind
	}{
		"too fast": {121, v1.IssueKind_ISSUE_KIND_THROTTLED},
		// The list read again is without the client.
		"the client is deleted since it was listed": {119, v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]string{"clients": listed, "client": refused(int(test.code))}, func(t *testing.T, executor integrations.Executor, _ *desk) {
				issue := &v1.Issue{Kind: test.want, ErrorCode: test.code}
				assert.Empty(t, cmp.Diff(&v1.ReadImportPageResponse{Issue: issue}, read(t, executor, ""), protocmp.Transform()))
				assert.Empty(t, cmp.Diff(&v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNKNOWN, Issue: issue}, check(t, executor), protocmp.Transform()))
			})
		})
	}
}

func TestAClientWithoutAnIDFailsThePage(t *testing.T) {
	each(t, map[string]string{"clients": `[{"id":0,"emails":"ada@example.com"}]`}, func(t *testing.T, executor integrations.Executor, _ *desk) {
		_, err := executor.ReadImportPage(t.Context(), importRequest(""))
		require.ErrorContains(t, err, "failed")
	})
}

func created(secret string, status int) string {
	return jsontest.Of(object{
		"secret": secret,
		"ticket": object{"id": 12, "status_id": status, "subject": "First msg", "message": "Private text", "email": "ada@example.com"},
		"client": object{"id": 2, "emails": list{object{"email": "ada@example.com"}}}, "custom_blocks": list{object{"secret_key": "block-secret"}},
	})
}

// changed is a change of a ticket's status, which Usedesk gives as a number or as a string.
func changed(before, after any) string {
	return jsontest.Of(object{"secret": applicationID, "trigger": object{
		"id": 204232, "trigger_id": nil, "user_id": 2, "ticket_id": 12, "data": list{object{"target": "status_id", "value": "2"}},
		"changed_at": "2026-12-01 13:00:00", "old_status": before, "new_status": after,
	}})
}

func callback(settings map[string]string, body string) *v1.VerifyCallbackRequest {
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion}, Method: http.MethodPost, Url: "https://example.com/hook",
		Body: []byte(body), Settings: settings,
	}
}

func deliverTo(t *testing.T, executor integrations.Executor, settings map[string]string, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	response, err := executor.VerifyCallback(t.Context(), callback(settings, body))
	require.NoError(t, err)
	return response
}

func deliver(t *testing.T, executor integrations.Executor, setting, body string) *v1.VerifyCallbackResponse {
	t.Helper()
	return deliverTo(t, executor, map[string]string{"applicationId": setting}, body)
}

// taken is the answer Usedesk counts as a success.
func taken() *v1.CallbackChallenge {
	return &v1.CallbackChallenge{StatusCode: http.StatusOK, Body: []byte("ok"), ContentType: "text/plain"}
}

func TestADeliveryIsCheckedByTheApplicationID(t *testing.T) {
	const (
		verified    = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
		unauthentic = v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC
		malformed   = v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
		unsupported = v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	)
	for name, test := range map[string]struct {
		setting, body  string
		outcome        v1.CallbackOutcome
		kind, delivery string
	}{
		"created":                {applicationID, created(applicationID, 8), verified, "opened", "12:opened"},
		"solved":                 {applicationID, changed(1, "2"), verified, "closed", "12:closed:204232"},
		"closed":                 {applicationID, changed(6, 3), verified, "closed", "12:closed:204232"},
		"solved, then closed":    {applicationID, changed(2, 3), unsupported, "", ""},
		"reopened":               {applicationID, changed(2, 1), unsupported, "", ""},
		"spam":                   {applicationID, created(applicationID, 7), unsupported, "", ""},
		"a mailing":              {applicationID, created(applicationID, 9), unsupported, "", ""},
		"a comment":              {applicationID, jsontest.Of(object{"secret": applicationID, "comment": object{"id": 5, "ticket_id": 12}}), unsupported, "", ""},
		"spam, then closed":      {applicationID, changed(7, 3), unsupported, "", ""},
		"deleted, then closed":   {applicationID, changed(4, 3), unsupported, "", ""},
		"merged, then closed":    {applicationID, changed(10, 3), unsupported, "", ""},
		"a number for an id":     {"321", `{"secret":321,"ticket":{"id":12,"status_id":8}}`, verified, "opened", "12:opened"},
		"a wrong number":         {"321", `{"secret":322,"ticket":{"id":12,"status_id":8}}`, unauthentic, "", ""},
		"a list for an id":       {"321", `{"secret":[321],"ticket":{"id":12,"status_id":8}}`, unauthentic, "", ""},
		"a wrong id":             {applicationID, created("guess", 8), unauthentic, "", ""},
		"a form":                 {applicationID, url.Values{"secret": {applicationID}}.Encode(), malformed, "", ""},
		"no ticket id":           {applicationID, jsontest.Of(object{"secret": applicationID, "ticket": object{"status_id": 8}}), malformed, "", ""},
		"a ticket id of nothing": {applicationID, jsontest.Edit(t, created(applicationID, 8), jsontest.Replace("/ticket/id", 0)), malformed, "", ""},
		"no id of the change":    {applicationID, jsontest.Edit(t, changed(1, 2), jsontest.Remove("/trigger/id")), malformed, "", ""},
		"no ticket of a change":  {applicationID, jsontest.Edit(t, changed(1, 2), jsontest.Remove("/trigger/ticket_id")), malformed, "", ""},
		"a ping with a ticket":   {applicationID, `{"ping":1796119200,"ticket":{"id":12,"status_id":8}}`, unauthentic, "", ""},
		"a ping with a change":   {applicationID, jsontest.Edit(t, changed(1, 2), jsontest.Add("/ping", 1796119200), jsontest.Remove("/secret")), unauthentic, "", ""},
		"a ping with a wrong id": {applicationID, `{"ping":1796119200,"secret":"guess"}`, unauthentic, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, d *desk) {
				response := deliver(t, executor, test.setting, test.body)
				assert.Empty(t, d.sent)
				if test.kind == "" {
					assert.Empty(t, cmp.Diff(&v1.VerifyCallbackResponse{Outcome: test.outcome}, response, protocmp.Transform()))
					return
				}
				want := &v1.VerifyCallbackResponse{
					Outcome: test.outcome, Acknowledgement: taken(),
					Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
						NotificationReferences: []*v1.NotificationReference{{Kind: test.kind, Id: "12", DeliveryId: test.delivery}},
					}},
				}
				assert.Empty(t, cmp.Diff(want, response, protocmp.Transform(), protocmp.IgnoreFields(&v1.NotificationReference{}, "facts")))
				references := response.GetBusinessEvents().GetNotificationReferences()
				require.Len(t, references, 1)
				var facts object
				require.NoError(t, json.Unmarshal(references[0].GetFacts(), &facts))
				for _, private := range []string{"ada@example.com", "Private text", "First msg", "block-secret", applicationID} {
					assert.NotContains(t, fmt.Sprint(facts), private)
				}
			})
		})
	}
}

func TestADeliveryThatIsNotPostedIsMalformed(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *desk) {
		req := callback(map[string]string{"applicationId": applicationID}, created(applicationID, 8))
		req.Method = http.MethodGet
		response, err := executor.VerifyCallback(t.Context(), req)
		require.NoError(t, err)
		want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
		assert.Empty(t, cmp.Diff(want, response, protocmp.Transform()))
	})
}

func TestASourceWithoutASecretTakesNoCallback(t *testing.T) {
	for name, settings := range map[string]map[string]string{"no settings": nil, "an empty secret": {"applicationId": ""}} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *desk) {
				// An empty id is the one that equals it.
				want := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
				assert.Empty(t, cmp.Diff(want, deliverTo(t, executor, settings, created("", 8)), protocmp.Transform()))
			})
		})
	}
}

// Usedesk saves the address only when its ping is taken, which may be before the id is entered here.
func TestThePingOfANewAddressIsTaken(t *testing.T) {
	for name, test := range map[string]struct{ setting, body string }{
		"before the id is entered": {"", `{"ping":1796119200}`},
		"after it":                 {applicationID, `{"ping":1796119200}`},
		"with the id":              {applicationID, jsontest.Of(object{"ping": 1796119200, "secret": applicationID})},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *desk) {
				want := &v1.VerifyCallbackResponse{
					Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED, Result: &v1.VerifyCallbackResponse_Challenge{Challenge: taken()},
				}
				assert.Empty(t, cmp.Diff(want, deliver(t, executor, test.setting, test.body), protocmp.Transform()))
			})
		})
	}
}

// ticketOf is a ticket with a client's message, an agent's reply listed first, and its history.
func ticketOf(status int, person any, starter string) string {
	return jsontest.Of(object{"ticket": object{
		"id": 12, "status_id": status, "subject": "First msg", "client_id": person, "company_id": 153561, "published_at": "2026-12-01 10:00:00",
		"comments": messages(starter), "changes": history,
	}})
}

// messages are an agent's reply, listed first, and the message that started the ticket.
func messages(starter string) list {
	return list{object{"id": 8, "message": "Private text", "from": "user"}, object{"id": 7, "message": "Private text", "from": starter}}
}

// history is the one of a ticket that was opened and then solved by the change of changed.
var history = list{
	object{"id": 204230, "changed_at": "2026-12-01 10:00:01", "old_status": 0, "new_status": 8},
	object{"id": 204232, "changed_at": "2026-12-01 13:00:00", "old_status": 1, "new_status": 2},
}

// tryResolve delivers a body and resolves what it refers to.
func tryResolve(t *testing.T, executor integrations.Executor, body, account string) (*v1.ResolveNotificationResponse, error) {
	t.Helper()
	references := deliver(t, executor, applicationID, body).GetBusinessEvents().GetNotificationReferences()
	require.Len(t, references, 1)
	return executor.ResolveNotification(t.Context(), &v1.ResolveNotificationRequest{
		Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: usedesk.SettingsVersion, Id: account, Access: integrations.ByCredentials(credentials)}, Reference: references[0],
	})
}

func resolve(t *testing.T, executor integrations.Executor, body, account string) *v1.ResolveNotificationResponse {
	t.Helper()
	response, err := tryResolve(t, executor, body, account)
	require.NoError(t, err)
	return response
}

func TestATicketEventIsAboutItsClient(t *testing.T) {
	const (
		byEmail = `{"email":"ada@example.com","firstName":"Ada","lastName":"Lovelace"}`
		byPhone = `[{"client":{"id":2,"name":"Ada","company_id":153561,"emails":[],"phones":[{"phone":""},{"phone":"79254697403"}]}}]`
	)
	for name, test := range map[string]struct{ body, client, action, message, at, traits, phone string }{
		"opened":   {created(applicationID, 8), ada, "Ticket Opened", "12:opened", "2026-12-01T10:00:00Z", byEmail, ""},
		"closed":   {changed(1, 2), ada, "Ticket Closed", "12:closed:204232", "2026-12-01T13:00:00Z", byEmail, ""},
		"by phone": {changed(1, 2), byPhone, "Ticket Closed", "12:closed:204232", "2026-12-01T13:00:00Z", `{"firstName":"Ada","phone":"+79254697403"}`, "+79254697403"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]string{"ticket": ticketOf(2, 2, "client"), "client": test.client}, func(t *testing.T, executor integrations.Executor, d *desk) {
				items := resolve(t, executor, test.body, company).GetOperations().GetItems()
				require.Len(t, items, 2)
				for _, item := range items {
					assert.Empty(t, item.GetUserId())
					assert.Equal(t, test.phone, item.GetPhone())
					assert.Equal(t, test.message, item.GetMessageId())
					assert.Equal(t, test.at, item.GetOccurredAt().AsTime().Format(time.RFC3339))
				}
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), test.traits)
				assert.Equal(t, test.action, items[1].GetTrack().GetAction())
				jsontest.Same(t, items[1].GetTrack().GetPropertiesJson(), `{"ticketId":"12"}`)
				assert.Equal(t, map[string]url.Values{"ticket": form("ticket_id", "12"), "client": form("client_id", "2")}, d.forms)
			})
		})
	}
}

func TestATicketEventTellsWhereItsClientLives(t *testing.T) {
	for name, test := range map[string]struct {
		addresses string
		place     object
	}{
		"a city":                  {`[{"country":"","city":" Самара ","address":"ул. Ленина, 1"}]`, object{"city": "Самара"}},
		"no address":              {`[]`, nil},
		"nulls":                   {`[{"country":null,"city":null}]`, nil},
		"a country in Russian":    {`[{"country":"Россия","city":"Самара"}]`, object{"city": "Самара", "country": "RU"}},
		"in English":              {`[{"country":"kazakhstan"}]`, object{"country": "KZ"}},
		"a code":                  {`[{"country":"by","city":"Минск"}]`, object{"city": "Минск", "country": "BY"}},
		"an everyday name":        {`[{"country":"США"}]`, object{"country": "US"}},
		"an abbreviation":         {`[{"country":"ОАЭ"}]`, object{"country": "AE"}},
		"an official name":        {`[{"country":"Российская Федерация"}]`, object{"country": "RU"}},
		"an unknown country":      {`[{"country":"Нарния","city":"Самара"}]`, object{"city": "Самара"}},
		"no country's code":       {`[{"country":"ZZ"}]`, nil},
		"a withdrawn code":        {`[{"country":"SU"}]`, nil},
		"no one country":          {`[{"country":"UN"}]`, nil},
		"an island of another":    {`[{"country":"AC"}]`, nil},
		"another everyday name":   {`[{"country":"Южная Корея"}]`, object{"country": "KR"}},
		"one address, not two":    {`[{"city":"Самара"},{"country":"Казахстан","city":"Алматы"}]`, object{"city": "Самара"}},
		"the first that says any": {`[{"country":"","city":""},{"city":"Казань"},{"city":"Самара"}]`, object{"city": "Казань"}},
	} {
		t.Run(name, func(t *testing.T) {
			person := jsontest.Edit(t, ada, jsontest.Add("/0/client/addresses", json.RawMessage(test.addresses)))
			each(t, map[string]string{"ticket": ticketOf(2, 2, "client"), "client": person}, func(t *testing.T, executor integrations.Executor, _ *desk) {
				items := resolve(t, executor, changed(1, 2), company).GetOperations().GetItems()
				require.Len(t, items, 2)
				traits := object{"email": "ada@example.com", "firstName": "Ada", "lastName": "Lovelace"}
				maps.Copy(traits, test.place)
				jsontest.Same(t, items[0].GetIdentify().GetTraitsJson(), jsontest.Of(traits))
			})
		})
	}
}

// skipped is an answer that records nothing, and why.
func skipped(reason string) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{
		Items: []*v1.EventSourceResult{{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}}},
	}}}
}

const byAgent = "the ticket was not started by a client"

// The sample in Usedesk's documentation leaves open whether the messages and the history stand in the ticket or
// beside it.
func TestATicketWithItsHistoryBesideIt(t *testing.T) {
	beside := func(starter string) string {
		return jsontest.Edit(t, ticketOf(2, 2, starter),
			jsontest.Add("/comments", messages(starter)),
			jsontest.Add("/changes", history), jsontest.Add("/ticket/rights", "write"),
			jsontest.Remove("/ticket/comments"), jsontest.Remove("/ticket/changes"))
	}
	t.Run("client", func(t *testing.T) {
		each(t, map[string]string{"ticket": beside("client"), "client": ada}, func(t *testing.T, executor integrations.Executor, _ *desk) {
			items := resolve(t, executor, changed(1, 2), company).GetOperations().GetItems()
			require.Len(t, items, 2)
			assert.Equal(t, "Ticket Closed", items[1].GetTrack().GetAction())
		})
	})
	t.Run("user", func(t *testing.T) {
		each(t, map[string]string{"ticket": beside("user"), "client": ada}, func(t *testing.T, executor integrations.Executor, _ *desk) {
			assert.Empty(t, cmp.Diff(skipped(byAgent), resolve(t, executor, changed(1, 2), company), protocmp.Transform()))
		})
	})
}

func TestTheFirstMessageTellsWhoStartedATicket(t *testing.T) {
	inOrder := list{object{"id": 7, "from": "client"}, object{"id": 8, "from": "user"}}
	for name, comments := range map[string]list{"listed in order": inOrder, "no messages": {}, "of nobody": {object{"id": 7}}} {
		t.Run(name, func(t *testing.T) {
			ticket := jsontest.Edit(t, ticketOf(2, 2, "client"), jsontest.Replace("/ticket/comments", comments))
			each(t, map[string]string{"ticket": ticket, "client": ada}, func(t *testing.T, executor integrations.Executor, _ *desk) {
				items := resolve(t, executor, changed(1, 2), company).GetOperations().GetItems()
				require.Len(t, items, 2)
				assert.Equal(t, "Ticket Closed", items[1].GetTrack().GetAction())
			})
		})
	}
}

func TestAnAnswerThatCannotBeTrustedFailsTheEvent(t *testing.T) {
	fine := ticketOf(2, 2, "client")
	for name, test := range map[string]struct {
		ticket, client string
		sent           []string
	}{
		// Every closing would be dropped in silence if an answer without the history read as one without the closing.
		"no history":          {jsontest.Edit(t, fine, jsontest.Remove("/ticket/changes"), jsontest.Add("/ticket/history", history)), ada, []string{"ticket"}},
		"a null history":      {jsontest.Edit(t, fine, jsontest.Replace("/ticket/changes", nil)), ada, []string{"ticket"}},
		"another ticket":      {jsontest.Edit(t, fine, jsontest.Replace("/ticket/id", 13)), ada, []string{"ticket"}},
		"a time of no format": {jsontest.Edit(t, fine, jsontest.Replace("/ticket/changes/1/changed_at", "yesterday")), ada, []string{"ticket"}},
		"another client":      {fine, jsontest.Edit(t, ada, jsontest.Replace("/0/client/id", 3)), []string{"ticket", "client"}},
		"no client":           {fine, `[]`, []string{"ticket", "client"}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]string{"ticket": test.ticket, "client": test.client}, func(t *testing.T, executor integrations.Executor, d *desk) {
				_, err := tryResolve(t, executor, changed(1, 2), company)
				require.ErrorContains(t, err, "failed")
				assert.Equal(t, test.sent, d.sent)
			})
		})
	}
}

func TestThePhoneOfAClientWithoutAnEmail(t *testing.T) {
	for name, test := range map[string]struct {
		numbers []string
		want    string
	}{
		"one":                        {[]string{"375291234567"}, "+375291234567"},
		"the one of a known country": {[]string{"99890123456", "79254697403"}, "+79254697403"},
		"of no known country":        {[]string{"442079460958"}, "442079460958"},
		"after an empty one":         {[]string{"", "37360123456"}, "+37360123456"},
		"dialled within the country": {[]string{"87011234567"}, "+77011234567"},
	} {
		t.Run(name, func(t *testing.T) {
			phones := lo.Map(test.numbers, func(number string, _ int) object { return object{"phone": number} })
			person := jsontest.Of(list{object{"client": object{"id": 2, "company_id": 153561, "emails": list{}, "phones": phones}}})
			each(t, map[string]string{"ticket": ticketOf(2, 2, "client"), "client": person}, func(t *testing.T, executor integrations.Executor, _ *desk) {
				items := resolve(t, executor, changed(1, 2), company).GetOperations().GetItems()
				require.Len(t, items, 2)
				assert.Equal(t, test.want, items[0].GetPhone())
				assert.Equal(t, test.want, items[1].GetPhone())
			})
		})
	}
}

func TestATicketThatIsNotRecorded(t *testing.T) {
	ignored := func(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
	}
	issue := func(kind v1.IssueKind, code int32) *v1.ResolveNotificationResponse {
		return &v1.ResolveNotificationResponse{Issue: &v1.Issue{Kind: kind, ErrorCode: code}}
	}
	const unasked = "the ticket is spam, a mailing, deleted or merged into another"
	notFound := ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND)
	throttled := issue(v1.IssueKind_ISSUE_KIND_THROTTLED, 121)
	fine := ticketOf(2, 2, "client")
	atTicket, atClient := []string{"ticket"}, []string{"ticket", "client"}
	for name, test := range map[string]struct {
		ticket, client, account string
		want                    *v1.ResolveNotificationResponse
		sent                    []string
	}{
		"gone":                {refused(113), ada, company, notFound, atTicket},
		"its client gone":     {fine, refused(119), company, notFound, atClient},
		"out of sight":        {refused(115), ada, company, ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), atTicket},
		"too fast":            {refused(121), ada, company, throttled, atTicket},
		"client too fast":     {fine, refused(121), company, throttled, atClient},
		"no ticket in it":     {`{}`, ada, company, issue(v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE, 0), atTicket},
		"another account":     {fine, ada, "7", issue(v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS, 0), atTicket},
		"merged":              {ticketOf(10, 2, "client"), ada, company, skipped(unasked), atTicket},
		"deleted":             {ticketOf(4, 2, "client"), ada, company, skipped(unasked), atTicket},
		"started by an agent": {ticketOf(2, 2, "user"), ada, company, skipped(byAgent), atTicket},
		"no client":           {ticketOf(2, nil, "client"), ada, company, skipped("the ticket has no client"), atTicket},
		"no such change":      {jsontest.Edit(t, fine, jsontest.Replace("/ticket/changes/1/id", 204299)), ada, company, skipped("the ticket's history has no such closing"), atTicket},
		"no closing by then":  {jsontest.Edit(t, fine, jsontest.Replace("/ticket/changes/1/new_status", 6)), ada, company, skipped("the ticket's history has no such closing"), atTicket},
		"a spammer":           {fine, jsontest.Edit(t, ada, jsontest.Replace("/0/client/spammer", 1)), company, skipped("the ticket's client is marked as spam"), atClient},
		"no address":          {fine, `[{"client":{"id":2,"company_id":153561,"emails":[],"phones":[]}}]`, company, skipped("the ticket's client has no email address or phone number"), atClient},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, map[string]string{"ticket": test.ticket, "client": test.client}, func(t *testing.T, executor integrations.Executor, d *desk) {
				assert.Empty(t, cmp.Diff(test.want, resolve(t, executor, changed(1, 2), test.account), protocmp.Transform()))
				assert.Equal(t, test.sent, d.sent)
			})
		})
	}
}

// An account saved in each settings version the adapter reads passes its check.
func TestSavedSettingsVersions(t *testing.T) {
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(usedesk.New(&http.Client{Transport: &desk{replies: map[string]string{"clients": listed, "client": ada}}})))
	integrationstest.SettingsVersions(t, registry, usedesk.ID,
		func(t *testing.T, executor integrations.Executor, version uint32, example integrationstest.SettingsExample) {
			report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
				Account: &v1.Account{ProviderId: usedesk.ID, SettingsVersion: version, Access: integrations.ByCredentials(example.Account)},
			})
			require.NoError(t, err)
			assert.Equal(t, v1.CheckState_CHECK_STATE_AVAILABLE, report.GetAccess())
			assert.Equal(t, company, report.GetAccountId())
		})
}
