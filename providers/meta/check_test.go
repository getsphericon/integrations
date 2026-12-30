package meta_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"google.golang.org/protobuf/proto"
)

func check(t *testing.T, executor integrations.Executor, use map[string]string) *v1.CheckConnectionResponse {
	t.Helper()
	report, err := executor.CheckConnection(t.Context(), &v1.CheckConnectionRequest{
		Account: &v1.Account{ProviderId: "meta", SettingsVersion: 2, Access: integrations.ByCredentials(credentials)}, UseSettings: use,
	})
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if strings.Contains(report.String(), "secret") {
		t.Fatalf("a credential or the provider's text reached the report %v", report)
	}
	return report
}

const (
	available   = v1.CheckState_CHECK_STATE_AVAILABLE
	unavailable = v1.CheckState_CHECK_STATE_UNAVAILABLE
	unknown     = v1.CheckState_CHECK_STATE_UNKNOWN

	noIssue  = v1.IssueKind_ISSUE_KIND_UNSPECIFIED
	badToken = v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS
	denied   = v1.IssueKind_ISSUE_KIND_PERMISSION_DENIED
	setup    = v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED
	later    = v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE
	slowDown = v1.IssueKind_ISSUE_KIND_THROTTLED
)

func TestCheckWithoutASenderAnswersForTheToken(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		access v1.CheckState
		issue  v1.IssueKind
	}{
		"good token":       {200, `{"id":"1220000000000001","name":"secret system user"}`, available, noIssue},
		"expired token":    {401, `{"error":{"code":190,"message":"secret"}}`, unavailable, badToken},
		"no permission":    {403, `{"error":{"code":10}}`, unavailable, denied},
		"throttled":        {400, `{"error":{"code":4}}`, unknown, slowDown},
		"outage":           {502, `<html>`, unknown, later},
		"garbled":          {200, `{`, unknown, later},
		"not Meta's error": {404, `nope`, unknown, later},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v27.0/me" || r.Header.Get("Authorization") != "Bearer "+token {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				answer(t, w, tc.status, tc.body)
			}), func(t *testing.T, executor integrations.Executor) {
				report := check(t, executor, nil)
				if report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue || report.GetSendQuota() != nil || len(report.GetFeatures()) != 0 {
					t.Fatalf("want %v/%v alone, got %v", tc.access, tc.issue, report)
				}
			})
		})
	}
}

// numberFixture answers the read of the sender's number.
func numberFixture(t *testing.T, status int, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v27.0/"+numberID ||
			r.URL.Query().Get("fields") != "display_phone_number,status,throughput,whatsapp_business_manager_messaging_limit" ||
			r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		answer(t, w, status, body)
	})
}

func TestCheckReportsTheNumberAndItsLimits(t *testing.T) {
	const day = `,"whatsapp_business_manager_messaging_limit":`
	for name, tc := range map[string]struct {
		body         string
		availability v1.CheckState
		issue        *v1.Issue
		perSecond    int64
		perDay       int64 // 0 for none
		display      string
	}{
		"connected":         {`"status":"CONNECTED","throughput":{"level":"STANDARD"}` + day + `"TIER_250"`, available, nil, 80, 250, ""},
		"upgraded":          {`"status":"CONNECTED","throughput":{"level":"HIGH"}` + day + `"TIER_100K"`, available, nil, 1000, 100_000, ""},
		"no level":          {`"status":"CONNECTED"` + day + `"TIER_2K"`, available, nil, 80, 2000, ""},
		"unknown level":     {`"status":"CONNECTED","throughput":{"level":"NOT_APPLICABLE"}` + day + `"TIER_UNLIMITED"`, available, nil, 80, 0, ""},
		"no limit told":     {`"status":"CONNECTED"`, available, nil, 80, 0, ""},
		"not connected":     {`"status":"PENDING"` + day + `"TIER_1K"`, unavailable, &v1.Issue{Kind: setup}, 80, 1000, ""},
		"flagged by status": {`"status":"FLAGGED"`, unavailable, &v1.Issue{Kind: setup}, 80, 0, ""},
		"named":             {`"status":"CONNECTED","display_phone_number":"+1 555-010-0100"`, available, nil, 80, 0, "+1 555-010-0100"},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, numberFixture(t, http.StatusOK, `{"id":"`+numberID+`",`+tc.body+`}`), func(t *testing.T, executor integrations.Executor) {
				report := check(t, executor, settings)
				var perDay *v1.SendQuota
				if tc.perDay != 0 {
					perDay = &v1.SendQuota{PerDay: new(tc.perDay)}
				}
				var reported map[string]string
				if tc.display != "" {
					reported = map[string]string{"displayPhoneNumber": tc.display}
				}
				want := &v1.CheckConnectionResponse{
					Access: available, SendQuota: perDay,
					Features: []*v1.FeatureCheck{{
						Capability: v1.Capability_CAPABILITY_WHATSAPP_SEND, Availability: tc.availability, Issue: tc.issue,
						SendQuota: &v1.SendQuota{PerSecond: new(tc.perSecond)}, UseSettings: reported,
					}},
				}
				if !proto.Equal(report, want) {
					t.Fatalf("want %v, got %v", want, report)
				}
			})
		})
	}
}

// A refusal of the token stops the Connection, one of the number its sender alone.
func TestCheckTellsWhatARefusalIsAbout(t *testing.T) {
	for name, tc := range map[string]struct {
		status       int
		code         string
		access       v1.CheckState
		issue        v1.IssueKind
		availability v1.CheckState // 0 for no feature
		featureIssue v1.IssueKind
	}{
		"expired token":     {401, "190", unavailable, badToken, 0, 0},
		"api exception":     {400, "0", unavailable, badToken, 0, 0},
		"no permission":     {400, "10", unavailable, denied, 0, 0},
		"no api permission": {403, "200", unavailable, denied, 0, 0},
		"access denied":     {400, "131005", available, noIssue, unavailable, denied},
		"account locked":    {400, "131031", available, noIssue, unavailable, denied},
		"policy block":      {400, "368", available, noIssue, unavailable, denied},
		"unpaid":            {400, "131042", available, noIssue, unavailable, denied},
		"unknown number":    {400, "100", available, noIssue, unavailable, setup},
		"throttled":         {429, "130429", unknown, slowDown, 0, 0},
		"account throttled": {400, "80007", unknown, slowDown, 0, 0},
		"outage":            {503, "2", unknown, later, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, numberFixture(t, tc.status, `{"error":{"message":"secret","code":`+tc.code+`}}`), func(t *testing.T, executor integrations.Executor) {
				report := check(t, executor, settings)
				if report.GetAccess() != tc.access || report.GetIssue().GetKind() != tc.issue || report.GetSendQuota() != nil {
					t.Fatalf("want %v/%v, got %v", tc.access, tc.issue, report)
				}
				if tc.availability == 0 {
					if len(report.GetFeatures()) != 0 {
						t.Fatalf("want no feature, got %v", report)
					}
					return
				}
				features := report.GetFeatures()
				if len(features) != 1 || features[0].GetAvailability() != tc.availability || features[0].GetIssue().GetKind() != tc.featureIssue {
					t.Fatalf("want %v/%v, got %v", tc.availability, tc.featureIssue, report)
				}
			})
		})
	}
}

func TestCheckCallsNothingForUnusableSettings(t *testing.T) {
	each(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
	}), func(t *testing.T, executor integrations.Executor) {
		report := check(t, executor, map[string]string{"phoneNumberId": "../me", "messagingAccountId": messagingAccountID})
		if features := report.GetFeatures(); report.GetAccess() != unknown || len(features) != 1 || features[0].GetIssue().GetKind() != setup {
			t.Fatalf("want the sender to need setup, got %v", report)
		}
		without, err := executor.CheckConnection(t.Context(),
			&v1.CheckConnectionRequest{Account: &v1.Account{ProviderId: "meta", SettingsVersion: 2, Access: integrations.ByCredentials(nil)}})
		if err != nil || without.GetAccess() != unavailable || without.GetIssue().GetKind() != badToken {
			t.Fatalf("want invalid credentials, got %v, %v", without, err)
		}
	})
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
	if err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("schema.json", document); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile("schema.json")
	if err != nil {
		t.Fatal(err)
	}
	instance := map[string]any{}
	for name, value := range values {
		instance[name] = value
	}
	if err := compiled.Validate(instance); err != nil {
		t.Fatalf("%s does not fit: %v", fmt.Sprint(values), err)
	}
	var schema setupSchema
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestManifestSeparatesTheAccountFromTheNumber(t *testing.T) {
	manifest := meta.New(nil, "").Manifest
	account := validate(t, manifest.GetAccountSchemaJson(), credentials)
	use := validate(t, manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_WHATSAPP_SEND.String()], settings)

	if !slices.Equal(account.Identity, []string{"appId"}) || !slices.Equal(use.Identity, []string{"phoneNumberId"}) {
		t.Errorf("unexpected identities %v and %v", account.Identity, use.Identity)
	}
	if !slices.Equal(account.Required, []string{"accessToken", "appId", "appSecret", "verifyToken"}) ||
		!slices.Equal(use.Required, []string{"phoneNumberId", "messagingAccountId"}) {
		t.Errorf("unexpected required fields %v and %v", account.Required, use.Required)
	}
	for _, field := range []string{"accessToken", "appSecret", "verifyToken"} {
		if !account.Properties[field].WriteOnly {
			t.Errorf("%s must be write-only", field)
		}
	}
	if !account.Properties["appSecret"].Callback || !account.Properties["verifyToken"].Callback || account.Properties["accessToken"].Callback {
		t.Error("only the webhook secrets are callback credentials")
	}
	if !use.Properties["displayPhoneNumber"].ReadOnly {
		t.Error("displayPhoneNumber must be read-only: Meta reports it")
	}
	if !manifest.GetPeriodicSendQuota() {
		t.Error("want periodic quota reads")
	}
	if !slices.Equal(manifest.GetRequiredCapabilities(), []v1.Capability{v1.Capability_CAPABILITY_WHATSAPP_SEND}) {
		t.Errorf("unexpected required capabilities %v", manifest.GetRequiredCapabilities())
	}
}
