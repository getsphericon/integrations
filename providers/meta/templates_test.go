package meta_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func templatesRequest() *v1.ListWhatsAppTemplatesRequest {
	return &v1.ListWhatsAppTemplatesRequest{Account: account(credentials), Settings: settings}
}

func templates(t *testing.T, executor integrations.Executor, request *v1.ListWhatsAppTemplatesRequest) *v1.ListWhatsAppTemplatesResponse {
	t.Helper()
	response, err := executor.ListWhatsAppTemplates(t.Context(), request)
	require.NoError(t, err)
	return response
}

// pages answers Meta's template list page by page, with a cursor to the next.
func pages(pages ...list) func(*http.Request) reply {
	return func(req *http.Request) reply {
		number := 0
		if after := req.URL.Query().Get("after"); after != "" {
			number, _ = strconv.Atoi(strings.TrimPrefix(after, "page"))
		}
		body := object{"data": pages[number]}
		if number+1 < len(pages) {
			body["paging"] = object{"cursors": object{"after": fmt.Sprintf("page%d", number+1)}, "next": "https://elsewhere.example.com/next"}
		}
		return reply{body: jsontest.Of(body)}
	}
}

func listed(definitions ...*v1.WhatsAppTemplateDefinition) *v1.ListWhatsAppTemplatesResponse {
	return &v1.ListWhatsAppTemplatesResponse{Templates: definitions}
}

func variable(placeholder, name string) *v1.WhatsAppTemplateVariable {
	return &v1.WhatsAppTemplateVariable{Placeholder: placeholder, ParameterName: name}
}

func TestListsEveryPageOfTemplatesOfEveryStatus(t *testing.T) {
	template := func(name, language, category, status string) object {
		return object{
			"name": name, "language": language, "category": category, "status": status, "parameter_format": "POSITIONAL",
			"components": list{object{"type": "BODY", "text": "Hi"}},
		}
	}
	definition := func(name, language, category, status string) *v1.WhatsAppTemplateDefinition {
		return &v1.WhatsAppTemplateDefinition{
			Name: name, Language: language, Category: category, Status: status, Fillable: true,
			ParameterFormat: v1.WhatsAppParameterFormat_WHATS_APP_PARAMETER_FORMAT_POSITIONAL, Body: &v1.WhatsAppTemplateBody{Text: "Hi"},
		}
	}
	answer := pages(
		list{template("sale", "en_US", "MARKETING", "APPROVED"), template("sale", "es", "MARKETING", "PENDING")},
		list{template("receipt", "en_US", "UTILITY", "REJECTED")},
		list{template("old", "en_US", "MARKETING", "PAUSED"), template("new", "en_US", "MARKETING", "SOMETHING_NEW")},
	)
	each(t, answer, func(t *testing.T, executor integrations.Executor, g *graph) {
		same(t, listed(
			definition("sale", "en_US", "MARKETING", "APPROVED"), definition("sale", "es", "MARKETING", "PENDING"),
			definition("receipt", "en_US", "UTILITY", "REJECTED"), definition("old", "en_US", "MARKETING", "PAUSED"),
			definition("new", "en_US", "MARKETING", "SOMETHING_NEW"),
		), templates(t, executor, templatesRequest()))
		page := func(after ...string) request {
			query := url.Values{"fields": {"name,language,category,status,components,parameter_format"}, "limit": {"100"}}
			if len(after) != 0 {
				query["after"] = after
			}
			return request{call: getTemplates, query: query}
		}
		wantSent(t, g, page(), page("page1"), page("page2"))
	})
}

func TestReportsWhatAPositionalTemplateNeeds(t *testing.T) {
	template := json.RawMessage(`{"name":"promo","language":"en","category":"MARKETING","status":"APPROVED","components":[
		{"type":"HEADER","format":"TEXT","text":"Sale for {{1}}"},
		{"type":"BODY","text":"{{2}} off for {{1}}, {{1}}"},
		{"type":"FOOTER","text":"Reply STOP to stop"},
		{"type":"BUTTONS","buttons":[
			{"type":"QUICK_REPLY","text":"Stop"},
			{"type":"URL","text":"Shop","url":"https://example.com/{{1}}"},
			{"type":"URL","text":"Home","url":"https://example.com"},
			{"type":"PHONE_NUMBER","text":"Call","phone_number":"+12025550100"}]}]}`)
	want := &v1.WhatsAppTemplateDefinition{
		Name: "promo", Language: "en", Category: "MARKETING", Status: "APPROVED", Fillable: true,
		ParameterFormat: v1.WhatsAppParameterFormat_WHATS_APP_PARAMETER_FORMAT_POSITIONAL,
		Header:          &v1.WhatsAppTemplateHeader{Text: "Sale for {{1}}", Variables: []*v1.WhatsAppTemplateVariable{variable("1", "")}},
		Body: &v1.WhatsAppTemplateBody{
			Text: "{{2}} off for {{1}}, {{1}}", Variables: []*v1.WhatsAppTemplateVariable{variable("1", ""), variable("2", "")},
		},
		Footer: "Reply STOP to stop",
		Buttons: []*v1.WhatsAppTemplateButton{
			{Kind: v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_QUICK_REPLY, Text: "Stop"},
			{
				Index: 1, Kind: v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_URL, Text: "Shop", Url: "https://example.com/{{1}}",
				Variables: []*v1.WhatsAppTemplateVariable{variable("1", "")},
			},
			{Index: 2, Kind: v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_URL, Text: "Home", Url: "https://example.com"},
			{Index: 3, Kind: v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_PHONE_NUMBER, Text: "Call", PhoneNumber: "+12025550100"},
		},
	}
	each(t, pages(list{template}), func(t *testing.T, executor integrations.Executor, _ *graph) {
		same(t, listed(want), templates(t, executor, templatesRequest()))
	})
}

func TestReportsNamedParametersAndMediaHeaders(t *testing.T) {
	for format, kind := range map[string]v1.WhatsAppMediaKind{
		"IMAGE":    v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE,
		"VIDEO":    v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_VIDEO,
		"DOCUMENT": v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_DOCUMENT,
	} {
		t.Run(format, func(t *testing.T) {
			template := object{
				"name": "promo", "language": "en", "category": "MARKETING", "status": "APPROVED", "parameter_format": "NAMED", "components": list{
					object{"type": "HEADER", "format": format},
					object{"type": "BODY", "text": "{{first_name}}, {{discount}} off"},
					object{"type": "BUTTONS", "buttons": list{object{"type": "URL", "text": "Shop", "url": "https://example.com/{{1}}"}}},
				},
			}
			want := &v1.WhatsAppTemplateDefinition{
				Name: "promo", Language: "en", Category: "MARKETING", Status: "APPROVED", Fillable: true,
				ParameterFormat: v1.WhatsAppParameterFormat_WHATS_APP_PARAMETER_FORMAT_NAMED,
				Header:          &v1.WhatsAppTemplateHeader{MediaKind: kind},
				Body: &v1.WhatsAppTemplateBody{
					Text:      "{{first_name}}, {{discount}} off",
					Variables: []*v1.WhatsAppTemplateVariable{variable("first_name", "first_name"), variable("discount", "discount")},
				},
				Buttons: []*v1.WhatsAppTemplateButton{{
					Kind: v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_URL, Text: "Shop", Url: "https://example.com/{{1}}",
					Variables: []*v1.WhatsAppTemplateVariable{variable("1", "")},
				}},
			}
			each(t, pages(list{template}), func(t *testing.T, executor integrations.Executor, _ *graph) {
				same(t, listed(want), templates(t, executor, templatesRequest()))
			})
		})
	}
}

func TestMarksATemplateTheSendCannotFill(t *testing.T) {
	body := object{"type": "BODY", "text": "Hi"}
	header := func(header object) object {
		header["type"] = "HEADER"
		return object{"components": list{header, body}}
	}
	button := func(button object) object {
		return object{"components": list{body, object{"type": "BUTTONS", "buttons": list{button}}}}
	}
	type kinds = []v1.WhatsAppButtonKind
	for name, test := range map[string]struct {
		template object
		fillable bool
		buttons  kinds
	}{
		"body alone":        {object{"components": list{body}}, true, nil},
		"one in the header": {header(object{"format": "TEXT", "text": "{{1}}"}), true, nil},
		"one in a URL":      {button(object{"type": "URL", "url": "https://example.com/{{1}}"}), true, kinds{v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_URL}},
		"coupon":            {button(object{"type": "COPY_CODE", "text": "Copy"}), false, kinds{v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_COPY_CODE}},
		"flow":              {button(object{"type": "FLOW", "text": "Open"}), false, kinds{v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_UNSPECIFIED}},
		"location":          {header(object{"format": "LOCATION"}), false, nil},
		"product header":    {header(object{"format": "PRODUCT"}), false, nil},
		"carousel":          {object{"components": list{body, object{"type": "CAROUSEL", "cards": list{}}}}, false, nil},
		"limited offer":     {object{"components": list{object{"type": "LIMITED_TIME_OFFER"}, body}}, false, nil},
		"two in the header": {header(object{"format": "TEXT", "text": "{{1}} {{2}}"}), false, nil},
		"two in a URL":      {button(object{"type": "URL", "url": "https://example.com/{{1}}/{{2}}"}), false, kinds{v1.WhatsAppButtonKind_WHATS_APP_BUTTON_KIND_URL}},
		"new format":        {object{"parameter_format": "SOMETHING", "components": list{body}}, false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, pages(list{test.template}), func(t *testing.T, executor integrations.Executor, _ *graph) {
				response := templates(t, executor, templatesRequest())
				assert.Nil(t, response.GetIssue())
				require.Len(t, response.GetTemplates(), 1)
				assert.Equal(t, test.fillable, response.GetTemplates()[0].GetFillable())
				var buttons kinds
				for _, button := range response.GetTemplates()[0].GetButtons() {
					buttons = append(buttons, button.GetKind())
				}
				assert.Equal(t, test.buttons, buttons)
			})
		})
	}
}

// Meta allows thousands of templates, more than gRPC takes in one message by default.
func TestListsAnAccountLargerThanADefaultGRPCMessage(t *testing.T) {
	page := list{}
	for range 100 {
		page = append(page, object{"name": "long", "components": list{object{"type": "BODY", "text": strings.Repeat("a", 1024)}}})
	}
	all := make([]list, 60)
	for i := range all {
		all[i] = page
	}
	each(t, pages(all...), func(t *testing.T, executor integrations.Executor, _ *graph) {
		response := templates(t, executor, templatesRequest())
		assert.Nil(t, response.GetIssue())
		assert.Len(t, response.GetTemplates(), 6000)
	})
}

// A list that could not be read to its end carries no template.
func TestAFailedLaterPageReturnsNoList(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  *v1.Issue
	}{
		"server error": {refusal(503, 2), issue(later, 2)},
		"garbled":      {reply{body: `{`}, issue(later, 0)},
		"no list":      {reply{body: `{}`}, issue(later, 0)},
		"a null list":  {reply{body: `{"data":null}`}, issue(later, 0)},
		"a cursor that stands still": {
			reply{body: `{"data":[],"paging":{"cursors":{"after":"page1"},"next":"https://elsewhere.example.com/next"}}`}, issue(later, 0),
		},
		"throttled": {refusal(400, 80008), issue(slowDown, 80008)},
	} {
		t.Run(name, func(t *testing.T) {
			first := pages(list{object{"name": "a"}}, list{})
			each(t, func(req *http.Request) reply {
				if req.URL.Query().Get("after") == "" {
					return first(req)
				}
				return test.reply
			}, func(t *testing.T, executor integrations.Executor, g *graph) {
				same(t, &v1.ListWhatsAppTemplatesResponse{Issue: test.want}, templates(t, executor, templatesRequest()))
				assert.Equal(t, []string{getTemplates, getTemplates}, g.calls())
			})
		})
	}
}

// An account without templates has an empty list, so an answer without one tells nothing of the account.
func TestAnAnswerWithoutAListIsNoEmptyAccount(t *testing.T) {
	for _, body := range []string{`{}`, `{"data":null}`} {
		t.Run(body, func(t *testing.T) {
			each(t, fixed(reply{body: body}), func(t *testing.T, executor integrations.Executor, g *graph) {
				same(t, &v1.ListWhatsAppTemplatesResponse{Issue: issue(later, 0)}, templates(t, executor, templatesRequest()))
				assert.Equal(t, []string{getTemplates}, g.calls())
			})
		})
	}
}

func TestListNamesMetasRefusals(t *testing.T) {
	for code, want := range map[int]v1.IssueKind{
		190:    badToken,
		200:    denied,
		131031: denied,
		4:      slowDown,
		// An unknown Messaging account id.
		100:    setup,
		999999: refused,
	} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			each(t, fixed(refusal(400, code)), func(t *testing.T, executor integrations.Executor, g *graph) {
				same(t, &v1.ListWhatsAppTemplatesResponse{Issue: issue(want, code)}, templates(t, executor, templatesRequest()))
				assert.Equal(t, []string{getTemplates}, g.calls())
			})
		})
	}
}

func TestListRefusesInvalidRequestsBeforeAnyCall(t *testing.T) {
	unsupported := v1.IssueKind_ISSUE_KIND_UNSUPPORTED
	for name, test := range map[string]struct {
		want   v1.IssueKind
		mutate func(*v1.ListWhatsAppTemplatesRequest)
	}{
		"other provider":       {unsupported, func(r *v1.ListWhatsAppTemplatesRequest) { r.Account.ProviderId = "other" }},
		"version not read":     {unsupported, func(r *v1.ListWhatsAppTemplatesRequest) { r.Account.SettingsVersion = 1 }},
		"no token":             {badToken, func(r *v1.ListWhatsAppTemplatesRequest) { r.Account = account(without(credentials, "accessToken")) }},
		"no Messaging account": {setup, func(r *v1.ListWhatsAppTemplatesRequest) { r.Settings = without(settings, "messagingAccountId") }},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, pages(list{}), func(t *testing.T, executor integrations.Executor, g *graph) {
				asked := templatesRequest()
				test.mutate(asked)
				same(t, &v1.ListWhatsAppTemplatesResponse{Issue: issue(test.want, 0)}, templates(t, executor, asked))
				assert.Empty(t, g.calls())
			})
		})
	}
}
