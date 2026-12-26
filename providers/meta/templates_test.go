package meta_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const templatesPath = "/v27.0/" + messagingAccountID + "/message_templates"

func templatesRequest() *v1.ListWhatsAppTemplatesRequest {
	return &v1.ListWhatsAppTemplatesRequest{
		ProviderId: "meta", SettingsVersion: 2, Credentials: credentials, Settings: settings,
	}
}

func list(t *testing.T, executor integrations.Executor, request *v1.ListWhatsAppTemplatesRequest) *v1.ListWhatsAppTemplatesResponse {
	t.Helper()
	response, err := executor.(integrations.WhatsAppTemplateLister).ListWhatsAppTemplates(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// pages answers Meta's template list, one fixture a page, with a cursor to the next.
func pages(t *testing.T, fixtures ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != templatesPath || r.Header.Get("Authorization") != "Bearer "+token {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		page := 0
		if after := r.URL.Query().Get("after"); after != "" {
			_, _ = fmt.Sscanf(after, "page%d", &page)
		}
		paging := ""
		if page+1 < len(fixtures) {
			paging = fmt.Sprintf(`,"paging":{"cursors":{"after":"page%d"},"next":"https://example.com/next"}`, page+1)
		}
		answer(t, w, http.StatusOK, `{"data":[`+fixtures[page]+`]`+paging+`}`)
	}
}

// wantTemplates compares the listed templates with their protobuf JSON form.
func wantTemplates(t *testing.T, got *v1.ListWhatsAppTemplatesResponse, want string) {
	t.Helper()
	var expected v1.ListWhatsAppTemplatesResponse
	if err := protojson.Unmarshal([]byte(`{"templates":[`+want+`]}`), &expected); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got, &expected) {
		t.Fatalf("want %v\ngot %v", protojson.Format(&expected), protojson.Format(got))
	}
}

func TestListsEveryPageOfTemplatesOfEveryStatus(t *testing.T) {
	template := func(name, language, category, status string) string {
		return fmt.Sprintf(`{"name":%q,"language":%q,"category":%q,"status":%q,"parameter_format":"POSITIONAL",`+
			`"components":[{"type":"BODY","text":"Hi"}]}`, name, language, category, status)
	}
	listed := func(name, language, category, status string) string {
		return fmt.Sprintf(`{"name":%q,"language":%q,"category":%q,"status":%q,`+
			`"parameterFormat":"WHATS_APP_PARAMETER_FORMAT_POSITIONAL","body":{"text":"Hi"},"fillable":true}`,
			name, language, category, status)
	}
	each(t, pages(t,
		template("sale", "en_US", "MARKETING", "APPROVED")+","+template("sale", "es", "MARKETING", "PENDING"),
		template("receipt", "en_US", "UTILITY", "REJECTED"),
		template("old", "en_US", "MARKETING", "PAUSED")+","+template("new", "en_US", "MARKETING", "SOMETHING_NEW"),
	), func(t *testing.T, executor integrations.Executor) {
		wantTemplates(t, list(t, executor, templatesRequest()), strings.Join([]string{
			listed("sale", "en_US", "MARKETING", "APPROVED"), listed("sale", "es", "MARKETING", "PENDING"),
			listed("receipt", "en_US", "UTILITY", "REJECTED"), listed("old", "en_US", "MARKETING", "PAUSED"),
			listed("new", "en_US", "MARKETING", "SOMETHING_NEW"),
		}, ","))
	})
}

func TestReportsWhatAPositionalTemplateNeeds(t *testing.T) {
	each(t, pages(t, `{"name":"promo","language":"en","category":"MARKETING","status":"APPROVED","components":[
		{"type":"HEADER","format":"TEXT","text":"Sale for {{1}}"},
		{"type":"BODY","text":"{{2}} off for {{1}}, {{1}}"},
		{"type":"FOOTER","text":"Reply STOP to stop"},
		{"type":"BUTTONS","buttons":[
			{"type":"QUICK_REPLY","text":"Stop"},
			{"type":"URL","text":"Shop","url":"https://example.com/{{1}}"},
			{"type":"URL","text":"Home","url":"https://example.com"},
			{"type":"PHONE_NUMBER","text":"Call","phone_number":"+12025550100"}]}]}`),
		func(t *testing.T, executor integrations.Executor) {
			wantTemplates(t, list(t, executor, templatesRequest()), `{
				"name":"promo","language":"en","category":"MARKETING","status":"APPROVED","fillable":true,
				"parameterFormat":"WHATS_APP_PARAMETER_FORMAT_POSITIONAL",
				"header":{"text":"Sale for {{1}}","variables":[{"placeholder":"1"}]},
				"body":{"text":"{{2}} off for {{1}}, {{1}}","variables":[{"placeholder":"1"},{"placeholder":"2"}]},
				"footer":"Reply STOP to stop",
				"buttons":[
					{"kind":"WHATS_APP_BUTTON_KIND_QUICK_REPLY","text":"Stop"},
					{"index":1,"kind":"WHATS_APP_BUTTON_KIND_URL","text":"Shop","url":"https://example.com/{{1}}","variables":[{"placeholder":"1"}]},
					{"index":2,"kind":"WHATS_APP_BUTTON_KIND_URL","text":"Home","url":"https://example.com"},
					{"index":3,"kind":"WHATS_APP_BUTTON_KIND_PHONE_NUMBER","text":"Call","phoneNumber":"+12025550100"}]}`)
		})
}

func TestReportsNamedParametersAndMediaHeaders(t *testing.T) {
	fixture := func(format string) string {
		return `{"name":"` + strings.ToLower(format) + `","language":"en","category":"MARKETING","status":"APPROVED",` +
			`"parameter_format":"NAMED","components":[{"type":"HEADER","format":"` + format + `"},` +
			`{"type":"BODY","text":"{{first_name}}, {{discount}} off"},` +
			`{"type":"BUTTONS","buttons":[{"type":"URL","text":"Shop","url":"https://example.com/{{1}}"}]}]}`
	}
	want := func(format string) string {
		return `{"name":"` + strings.ToLower(format) + `","language":"en","category":"MARKETING","status":"APPROVED",` +
			`"fillable":true,"parameterFormat":"WHATS_APP_PARAMETER_FORMAT_NAMED",` +
			`"header":{"mediaKind":"WHATS_APP_MEDIA_KIND_` + format + `"},` +
			`"body":{"text":"{{first_name}}, {{discount}} off","variables":[` +
			`{"placeholder":"first_name","parameterName":"first_name"},{"placeholder":"discount","parameterName":"discount"}]},` +
			`"buttons":[{"kind":"WHATS_APP_BUTTON_KIND_URL","text":"Shop","url":"https://example.com/{{1}}",` +
			`"variables":[{"placeholder":"1"}]}]}`
	}
	each(t, pages(t, fixture("IMAGE")+","+fixture("VIDEO")+","+fixture("DOCUMENT")),
		func(t *testing.T, executor integrations.Executor) {
			wantTemplates(t, list(t, executor, templatesRequest()),
				want("IMAGE")+","+want("VIDEO")+","+want("DOCUMENT"))
		})
}

func TestMarksATemplateTheSendCannotFill(t *testing.T) {
	const body = `{"type":"BODY","text":"Hi"}`
	cases := map[string]string{
		"coupon":            body + `,{"type":"BUTTONS","buttons":[{"type":"COPY_CODE","text":"Copy"}]}`,
		"flow":              body + `,{"type":"BUTTONS","buttons":[{"type":"FLOW","text":"Open"}]}`,
		"location":          `{"type":"HEADER","format":"LOCATION"},` + body,
		"product header":    `{"type":"HEADER","format":"PRODUCT"},` + body,
		"carousel":          body + `,{"type":"CAROUSEL","cards":[]}`,
		"limited offer":     `{"type":"LIMITED_TIME_OFFER"},` + body,
		"two in the header": `{"type":"HEADER","format":"TEXT","text":"{{1}} {{2}}"},` + body,
		"two in a URL":      body + `,{"type":"BUTTONS","buttons":[{"type":"URL","url":"https://example.com/{{1}}/{{2}}"}]}`,
	}
	var fixtures []string
	for name, components := range cases {
		fixtures = append(fixtures, fmt.Sprintf(`{"name":%q,"components":[%s]}`, name, components))
	}
	fixtures = append(fixtures, `{"name":"new format","parameter_format":"SOMETHING","components":[`+body+`]}`)
	each(t, pages(t, strings.Join(fixtures, ",")), func(t *testing.T, executor integrations.Executor) {
		templates := list(t, executor, templatesRequest()).GetTemplates()
		if len(templates) != len(fixtures) {
			t.Fatalf("want %d templates, got %v", len(fixtures), templates)
		}
		for _, template := range templates {
			if template.GetFillable() {
				t.Errorf("%s: want a template the send cannot fill, got %v", template.GetName(), template)
			}
		}
	})
}

// Meta allows thousands of templates, more than gRPC takes in one message by default.
func TestListsAnAccountLargerThanADefaultGRPCMessage(t *testing.T) {
	one := fmt.Sprintf(`{"name":"long","components":[{"type":"BODY","text":%q}]}`, strings.Repeat("a", 1024))
	page := strings.Repeat(one+",", 99) + one
	fixtures := make([]string, 60)
	for i := range fixtures {
		fixtures[i] = page
	}
	each(t, pages(t, fixtures...), func(t *testing.T, executor integrations.Executor) {
		if got := len(list(t, executor, templatesRequest()).GetTemplates()); got != 6000 {
			t.Fatalf("want 6000 templates, got %d", got)
		}
	})
}

// A list that could not be read to its end carries no template.
func TestAFailedLaterPageReturnsNoList(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   *v1.ListWhatsAppTemplatesResponse
	}{
		"server error": {503, `{"error":{"code":2}}`, &v1.ListWhatsAppTemplatesResponse{
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
		}},
		"garbled": {200, `{`, &v1.ListWhatsAppTemplatesResponse{
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
		}},
		"a cursor that stands still": {200, `{"data":[],"paging":{"cursors":{"after":"page1"},"next":"x"}}`, &v1.ListWhatsAppTemplatesResponse{
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
		}},
		"throttled": {400, `{"error":{"code":80008}}`, &v1.ListWhatsAppTemplatesResponse{
			Diagnostic: v1.Diagnostic_DIAGNOSTIC_THROTTLED, FailureKind: v1.FailureKind_FAILURE_KIND_THROTTLED, ErrorCode: 80008,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			first := pages(t, `{"name":"a"}`, "")
			each(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("after") == "" {
					first(w, r)
					return
				}
				answer(t, w, tc.status, tc.body)
			}), func(t *testing.T, executor integrations.Executor) {
				if got := list(t, executor, templatesRequest()); !proto.Equal(got, tc.want) {
					t.Fatalf("want %v, got %v", tc.want, got)
				}
			})
		})
	}
}

func TestListClassifiesMetasRefusalsAsTheSendDoes(t *testing.T) {
	for code, want := range map[int32]verdict{
		190:    {v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION},
		200:    {v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION},
		131031: {v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION},
		4:      {v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED},
		// An unknown Messaging account id.
		100:    {v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, v1.FailureKind_FAILURE_KIND_VALIDATION},
		999999: {v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_AMBIGUOUS},
	} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			each(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				answer(t, w, http.StatusBadRequest, fmt.Sprintf(`{"error":{"message":"leaks %s","code":%d}}`, token, code))
			}), func(t *testing.T, executor integrations.Executor) {
				response := list(t, executor, templatesRequest())
				got := verdict{response.GetDiagnostic(), response.GetFailureKind()}
				if got != want || response.GetErrorCode() != code || len(response.GetTemplates()) != 0 ||
					strings.Contains(response.String(), "leaks") {
					t.Fatalf("want %+v with code %d, got %v", want, code, response)
				}
			})
		})
	}
}

func TestListRefusesInvalidRequestsBeforeAnyCall(t *testing.T) {
	each(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("a refused request reached the provider")
	}), func(t *testing.T, executor integrations.Executor) {
		for name, tc := range map[string]struct {
			diagnostic v1.Diagnostic
			mutate     func(*v1.ListWhatsAppTemplatesRequest)
		}{
			"no provider":      {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.ListWhatsAppTemplatesRequest) { r.ProviderId = "" }},
			"no version":       {v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, func(r *v1.ListWhatsAppTemplatesRequest) { r.SettingsVersion = 0 }},
			"other provider":   {v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, func(r *v1.ListWhatsAppTemplatesRequest) { r.ProviderId = "other" }},
			"version not read": {v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER, func(r *v1.ListWhatsAppTemplatesRequest) { r.SettingsVersion = 1 }},
			"no token":         {v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, func(r *v1.ListWhatsAppTemplatesRequest) { r.Credentials = nil }},
			"no account": {v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS, func(r *v1.ListWhatsAppTemplatesRequest) {
				r.Settings = map[string]string{"phoneNumberId": numberID}
			}},
			"not UTF-8": {v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8, func(r *v1.ListWhatsAppTemplatesRequest) {
				r.Credentials = map[string]string{"accessToken": "\xff"}
			}},
		} {
			request := templatesRequest()
			tc.mutate(request)
			if got := list(t, executor, request); got.GetDiagnostic() != tc.diagnostic {
				t.Errorf("%s: want %v, got %v", name, tc.diagnostic, got)
			}
		}
	})
}

func TestSendsNamedParameters(t *testing.T) {
	const want = `{"messaging_product":"whatsapp","recipient_type":"individual","to":"+12025550101","type":"template",` +
		`"template":{"name":"hello","language":{"code":"en"},"components":[` +
		`{"type":"header","parameters":[{"type":"text","parameter_name":"shop","text":"Acme"}]},` +
		`{"type":"body","parameters":[{"type":"text","parameter_name":"first_name","text":"Ann"}]},` +
		`{"type":"button","sub_type":"url","index":"0","parameters":[{"type":"text","parameter_name":"code","text":"ann"}]}]}}`
	each(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != want {
			t.Errorf("unexpected body %s", body)
		}
		answer(t, w, http.StatusOK, `{"messages":[{"id":"wamid.X"}]}`)
	}), func(t *testing.T, executor integrations.Executor) {
		request := sendRequest()
		request.Template = &v1.WhatsAppTemplate{
			Name: "hello", Language: "en",
			Header:         &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Name: "shop", Text: "Acme"}},
			BodyParameters: []*v1.WhatsAppParameter{{Name: "first_name", Text: "Ann"}},
			UrlButtons:     []*v1.WhatsAppURLButton{{ParameterName: "code", Suffix: "ann"}},
		}
		response, err := send(t, executor, request)
		if err != nil || response.GetOutcome() != v1.SendOutcome_SEND_OUTCOME_ACCEPTED {
			t.Fatalf("want acceptance, got %v, %v", response, err)
		}
	})
}
