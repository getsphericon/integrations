package meta_test

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/samber/lo"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func check(t *testing.T, executor integrations.Executor, credentials, use map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{Account: account(credentials), UseSettings: use})
	require.NoError(t, err)
	return report
}

const (
	available   = v1.CheckState_CHECK_STATE_AVAILABLE
	unavailable = v1.CheckState_CHECK_STATE_UNAVAILABLE
	unknown     = v1.CheckState_CHECK_STATE_UNKNOWN

	badToken = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	denied   = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	setup    = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	later    = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	slowDown = v1.IssueKind_ISSUE_KIND_THROTTLED
	refused  = v1.IssueKind_ISSUE_KIND_REQUEST_REFUSED
)

// issue is one of this kind with Meta's code, 0 for none.
func issue(kind v1.IssueKind, code int) *v1.Issue {
	return &v1.Issue{Kind: kind, ErrorCode: int32(code)}
}

// withoutSend is the report of a sender that cannot send.
func withoutSend(access v1.CheckState, issue *v1.Issue) *v1.CheckConnectionResponse {
	return &v1.CheckConnectionResponse{Access: access, Features: []*v1.FeatureCheck{{
		Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: unavailable, Issue: issue,
	}}}
}

func TestCheckWithoutASenderAnswersForTheToken(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  *v1.CheckConnectionResponse
	}{
		"good token":         {reply{body: `{"id":"1220000000000001","name":"secret system user"}`}, &v1.CheckConnectionResponse{Access: available}},
		"expired token":      {refusal(401, 190), &v1.CheckConnectionResponse{Access: unavailable, Issue: issue(badToken, 190)}},
		"no permission":      {refusal(403, 10), &v1.CheckConnectionResponse{Access: unavailable, Issue: issue(denied, 10)}},
		"throttled":          {refusal(400, 4), &v1.CheckConnectionResponse{Access: unknown, Issue: issue(slowDown, 4)}},
		"throttled, no JSON": {reply{status: 429, body: `slow down`}, &v1.CheckConnectionResponse{Access: unknown, Issue: issue(slowDown, 0)}},
		"refused request":    {refusal(400, 100), &v1.CheckConnectionResponse{Access: unknown, Issue: issue(refused, 100)}},
		"outage":             {reply{status: 502, body: `<html>`}, &v1.CheckConnectionResponse{Access: unknown, Issue: issue(later, 0)}},
		"garbled":            {reply{body: `{`}, &v1.CheckConnectionResponse{Access: unknown, Issue: issue(later, 0)}},
		"not Meta's error":   {reply{status: 404, body: `nope`}, &v1.CheckConnectionResponse{Access: unknown, Issue: issue(later, 0)}},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, g *graph) {
				same(t, test.want, check(t, executor, credentials, nil))
				assert.Equal(t, []string{getUser}, g.calls())
			})
		})
	}
}

// wantNumberRead checks that Meta was asked once, for what the check of a number needs.
func wantNumberRead(t *testing.T, g *graph) {
	t.Helper()
	assert.Equal(t, []request{{call: getNumber, query: url.Values{
		"fields": {"display_phone_number,status,throughput,whatsapp_business_manager_messaging_limit"},
	}}}, g.sent())
}

func TestCheckReportsTheNumberAndItsLimits(t *testing.T) {
	const day = "whatsapp_business_manager_messaging_limit"
	level := func(name string) object { return object{"level": name} }
	for name, test := range map[string]struct {
		number       object
		availability v1.CheckState
		issue        *v1.Issue
		perSecond    int64
		perDay       int64 // 0 for none
		display      string
	}{
		"connected":         {object{"status": "CONNECTED", "throughput": level("STANDARD"), day: "TIER_250"}, available, nil, 80, 250, ""},
		"upgraded":          {object{"status": "CONNECTED", "throughput": level("HIGH"), day: "TIER_100K"}, available, nil, 1000, 100_000, ""},
		"no level":          {object{"status": "CONNECTED", day: "TIER_2K"}, available, nil, 80, 2000, ""},
		"unknown level":     {object{"status": "CONNECTED", "throughput": level("NOT_APPLICABLE"), day: "TIER_UNLIMITED"}, available, nil, 80, 0, ""},
		"no limit told":     {object{"status": "CONNECTED"}, available, nil, 80, 0, ""},
		"not connected":     {object{"status": "PENDING", day: "TIER_1K"}, unavailable, issue(setup, 0), 80, 1000, ""},
		"flagged by status": {object{"status": "FLAGGED"}, unavailable, issue(setup, 0), 80, 0, ""},
		"named":             {object{"status": "CONNECTED", "display_phone_number": "+1 555-010-0100"}, available, nil, 80, 0, "+1 555-010-0100"},
	} {
		t.Run(name, func(t *testing.T) {
			test.number["id"] = numberID
			want := &v1.CheckConnectionResponse{Access: available, Features: []*v1.FeatureCheck{{
				Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: test.availability, Issue: test.issue,
				SendQuota: &v1.SendQuota{PerSecond: new(test.perSecond)},
			}}}
			if test.perDay != 0 {
				want.SendQuota = &v1.SendQuota{PerDay: new(test.perDay)}
			}
			if test.display != "" {
				want.Features[0].UseSettings = map[string]string{"displayPhoneNumber": test.display}
			}
			each(t, fixed(reply{body: jsontest.Of(test.number)}), func(t *testing.T, executor integrations.Executor, g *graph) {
				same(t, want, check(t, executor, credentials, settings))
				wantNumberRead(t, g)
			})
		})
	}
}

// A refusal of the token stops the Connection, one of the number its sender alone.
func TestCheckTellsWhatARefusalIsAbout(t *testing.T) {
	ofTheAccount := func(access v1.CheckState, kind v1.IssueKind) func(code int) *v1.CheckConnectionResponse {
		return func(code int) *v1.CheckConnectionResponse {
			return &v1.CheckConnectionResponse{Access: access, Issue: issue(kind, code)}
		}
	}
	ofTheSender := func(kind v1.IssueKind) func(code int) *v1.CheckConnectionResponse {
		return func(code int) *v1.CheckConnectionResponse { return withoutSend(available, issue(kind, code)) }
	}
	for name, test := range map[string]struct {
		status, code int
		want         func(code int) *v1.CheckConnectionResponse
	}{
		"expired token":     {401, 190, ofTheAccount(unavailable, badToken)},
		"api exception":     {400, 0, ofTheAccount(unavailable, badToken)},
		"no permission":     {400, 10, ofTheAccount(unavailable, denied)},
		"no api permission": {403, 200, ofTheAccount(unavailable, denied)},
		"access denied":     {400, 131005, ofTheSender(denied)},
		"account locked":    {400, 131031, ofTheSender(denied)},
		"policy block":      {400, 368, ofTheSender(denied)},
		"unpaid":            {400, 131042, ofTheSender(denied)},
		"unknown number":    {400, 100, ofTheSender(setup)},
		"throttled":         {429, 130429, ofTheAccount(unknown, slowDown)},
		"account throttled": {400, 80007, ofTheAccount(unknown, slowDown)},
		"outage":            {503, 2, ofTheAccount(unknown, later)},
		// The status decides where the code alone would be the sender's.
		"throttled by status": {429, 100, ofTheAccount(unknown, slowDown)},
		"timeout":             {408, 100, ofTheAccount(unknown, later)},
		"redirect":            {302, 100, ofTheAccount(unknown, later)},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(refusal(test.status, test.code)), func(t *testing.T, executor integrations.Executor, g *graph) {
				same(t, test.want(test.code), check(t, executor, credentials, settings))
				wantNumberRead(t, g)
			})
		})
	}
}

func TestCheckCallsNothingForUnusableSettings(t *testing.T) {
	noAccess := &v1.CheckConnectionResponse{Access: unavailable, Issue: issue(badToken, 0)}
	for name, test := range map[string]struct {
		credentials, use map[string]string
		want             *v1.CheckConnectionResponse
	}{
		"a number with a path": {credentials, with(settings, "phoneNumberId", "../me"), withoutSend(unknown, issue(setup, 0))},
		"no credentials":       {nil, nil, noAccess},
		"no token":             {without(credentials, "accessToken"), settings, noAccess},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(reply{body: `{"id":"1"}`}), func(t *testing.T, executor integrations.Executor, g *graph) {
				same(t, test.want, check(t, executor, test.credentials, test.use))
				assert.Empty(t, g.calls())
			})
		})
	}
}

type setupSchema struct {
	Identity   []string `json:"x-identity"`
	Required   []string `json:"required"`
	Properties map[string]struct {
		WriteOnly bool `json:"writeOnly"`
		ReadOnly  bool `json:"readOnly"`
		Callback  bool `json:"x-callback"`
	} `json:"properties"`
}

// validate compiles the schema, checks the settings against it and returns what it declares.
func validate(t *testing.T, raw string, values map[string]string) setupSchema {
	t.Helper()
	document, err := jsonschema.UnmarshalJSON(strings.NewReader(raw))
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("schema.json", document))
	compiled, err := compiler.Compile("schema.json")
	require.NoError(t, err)
	instance := lo.MapValues(values, func(value string, _ string) any { return value })
	require.NoError(t, compiled.Validate(instance))
	var schema setupSchema
	require.NoError(t, json.Unmarshal([]byte(raw), &schema))
	return schema
}

func TestManifestSeparatesTheAccountFromTheNumber(t *testing.T) {
	manifest := meta.New(nil, "").Manifest
	account := validate(t, manifest.GetAccountSchemaJson(), credentials)
	use := validate(t, manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_WHATSAPP_SEND.String()], settings)

	assert.Equal(t, []string{"appId"}, account.Identity)
	assert.Equal(t, []string{"phoneNumberId"}, use.Identity)
	assert.Equal(t, []string{"accessToken", "appId", "appSecret", "verifyToken"}, account.Required)
	assert.Equal(t, []string{"phoneNumberId", "messagingAccountId"}, use.Required)
	for _, field := range []string{"accessToken", "appSecret", "verifyToken"} {
		assert.True(t, account.Properties[field].WriteOnly, field)
	}
	// Only the webhook secrets are callback credentials.
	for field, callback := range map[string]bool{"appSecret": true, "verifyToken": true, "accessToken": false, "appId": false} {
		require.Contains(t, account.Properties, field)
		assert.Equal(t, callback, account.Properties[field].Callback, field)
	}
	// Meta reports it.
	assert.True(t, use.Properties["displayPhoneNumber"].ReadOnly)
	assert.True(t, manifest.GetPeriodicSendQuota())
	assert.Equal(t, []v1.Capability{v1.Capability_CAPABILITY_WHATSAPP_SEND}, manifest.GetRequiredCapabilities())
}
