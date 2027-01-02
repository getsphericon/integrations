package meta_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/internal/jsontest"
	"github.com/getsphericon/integrations/providers/meta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func sendRequest() *v1.SendWhatsAppRequest {
	return &v1.SendWhatsAppRequest{
		Account: account(credentials), Settings: settings, To: "+12025550101",
		Template: &v1.WhatsAppTemplate{
			Name: "spring_sale", Language: "en_US", BodyParameters: []*v1.WhatsAppParameter{{Text: "Ann"}, {Text: "20%"}},
			Header: &v1.WhatsAppTemplate_HeaderMedia{HeaderMedia: &v1.WhatsAppMedia{
				Kind: v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_IMAGE, Link: "https://example.com/sale.png",
			}},
			UrlButtons: []*v1.WhatsAppURLButton{{Index: 1, Suffix: "ann"}},
		},
	}
}

func send(t *testing.T, executor integrations.Executor, request *v1.SendWhatsAppRequest) *v1.SendWhatsAppResponse {
	t.Helper()
	response, err := executor.SendWhatsApp(t.Context(), request)
	require.NoError(t, err)
	return response
}

// taken is Meta's answer to a message it accepts, and accepted what the adapter makes of it.
var (
	taken = reply{body: jsontest.Of(object{
		"messaging_product": "whatsapp", "contacts": list{object{"input": "12025550101", "wa_id": "12025550101"}},
		"messages": list{object{"id": "wamid.ACCEPTED"}},
	})}
	accepted = &v1.SendWhatsAppResponse{
		Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: "wamid.ACCEPTED",
	}
)

// notSent is a definite refusal with Meta's code, 0 for none.
func notSent(diagnostic v1.Diagnostic, kind v1.FailureKind, code int) *v1.SendWhatsAppResponse {
	return &v1.SendWhatsAppResponse{Result: &v1.SendResult{
		Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: diagnostic, FailureKind: kind, ErrorCode: int32(code),
	}}
}

// unconfirmed is the result of a message that Meta may have taken.
func unconfirmed(diagnostic v1.Diagnostic) *v1.SendWhatsAppResponse {
	return &v1.SendWhatsAppResponse{Result: &v1.SendResult{
		Outcome: v1.SendOutcome_SEND_OUTCOME_UNCONFIRMED, Diagnostic: diagnostic, FailureKind: v1.FailureKind_FAILURE_KIND_AMBIGUOUS,
	}}
}

func TestSendsATemplateToTheMarketingEndpoint(t *testing.T) {
	media := func(kind v1.WhatsAppMediaKind) *v1.WhatsAppTemplate {
		return &v1.WhatsAppTemplate{Name: "hello", Language: "en", Header: &v1.WhatsAppTemplate_HeaderMedia{
			HeaderMedia: &v1.WhatsAppMedia{Kind: kind, Link: "https://example.com/file"},
		}}
	}
	file := object{"link": "https://example.com/file"}
	for name, test := range map[string]struct {
		template *v1.WhatsAppTemplate
		want     object
	}{
		"image, body and button": {sendRequest().GetTemplate(), object{
			"name": "spring_sale", "language": object{"code": "en_US"}, "components": list{
				object{"type": "header", "parameters": list{object{"type": "image", "image": object{"link": "https://example.com/sale.png"}}}},
				object{"type": "body", "parameters": list{object{"type": "text", "text": "Ann"}, object{"type": "text", "text": "20%"}}},
				object{"type": "button", "sub_type": "url", "index": "1", "parameters": list{object{"type": "text", "text": "ann"}}},
			},
		}},
		"text header alone": {
			&v1.WhatsAppTemplate{Name: "hello", Language: "en", Header: &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Text: "Hi"}}},
			object{"name": "hello", "language": object{"code": "en"}, "components": list{
				object{"type": "header", "parameters": list{object{"type": "text", "text": "Hi"}}},
			}},
		},
		"video": {media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_VIDEO), object{
			"name": "hello", "language": object{"code": "en"}, "components": list{
				object{"type": "header", "parameters": list{object{"type": "video", "video": file}}},
			},
		}},
		"document": {media(v1.WhatsAppMediaKind_WHATS_APP_MEDIA_KIND_DOCUMENT), object{
			"name": "hello", "language": object{"code": "en"}, "components": list{
				object{"type": "header", "parameters": list{object{"type": "document", "document": file}}},
			},
		}},
		"named parameters": {
			&v1.WhatsAppTemplate{
				Name: "hello", Language: "en",
				Header:         &v1.WhatsAppTemplate_HeaderText{HeaderText: &v1.WhatsAppParameter{Name: "shop", Text: "Acme"}},
				BodyParameters: []*v1.WhatsAppParameter{{Name: "first_name", Text: "Ann"}},
				UrlButtons:     []*v1.WhatsAppURLButton{{ParameterName: "code", Suffix: "ann"}},
			},
			object{"name": "hello", "language": object{"code": "en"}, "components": list{
				object{"type": "header", "parameters": list{object{"type": "text", "parameter_name": "shop", "text": "Acme"}}},
				object{"type": "body", "parameters": list{object{"type": "text", "parameter_name": "first_name", "text": "Ann"}}},
				object{"type": "button", "sub_type": "url", "index": "0", "parameters": list{object{"type": "text", "parameter_name": "code", "text": "ann"}}},
			}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(taken), func(t *testing.T, executor integrations.Executor, g *graph) {
				message := sendRequest()
				message.Template = test.template
				same(t, accepted, send(t, executor, message))
				wantSent(t, g, request{call: sendMarketing, query: url.Values{}, media: "application/json", body: jsontest.Of(object{
					"messaging_product": "whatsapp", "recipient_type": "individual", "to": "+12025550101", "type": "template", "template": test.want,
				})})
			})
		})
	}
}

// A utility template is refused by the marketing endpoint and is never sent to /messages.
func TestSendNeverFallsBackToTheMessagesEndpoint(t *testing.T) {
	each(t, fixed(refusal(400, 134100)), func(t *testing.T, executor integrations.Executor, g *graph) {
		same(t, notSent(v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT, 134100), send(t, executor, sendRequest()))
		assert.Equal(t, []string{sendMarketing}, g.calls())
	})
}

func TestSendClassifiesMetasRefusals(t *testing.T) {
	for _, test := range []struct {
		diagnostic v1.Diagnostic
		kind       v1.FailureKind
		codes      []int
	}{
		{v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION, []int{0, 190}},
		{v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION, []int{3, 10, 200, 299}},
		{
			v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION,
			[]int{131005, 131031, 368, 131042, 131037, 131045, 133006, 133010},
		},
		{
			v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT,
			[]int{132001, 132015, 132016, 134100, 134101, 134102},
		},
		{v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED, []int{4, 80007, 130429, 131048, 131056, 131057}},
		{v1.Diagnostic_DIAGNOSTIC_MARKETING_STOPPED, v1.FailureKind_FAILURE_KIND_OPTED_OUT, []int{131050}},
		{v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED, v1.FailureKind_FAILURE_KIND_THROTTLED, []int{131049, 131066, 130472}},
		{v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, v1.FailureKind_FAILURE_KIND_DESTINATION, []int{131026, 131021, 130403, 130497}},
		{
			v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT,
			[]int{100, 131008, 131009, 131047, 131053, 132000, 132005, 132012, 132018, 999999},
		},
	} {
		for _, code := range test.codes {
			t.Run(fmt.Sprint(code), func(t *testing.T) {
				each(t, fixed(refusal(400, code)), func(t *testing.T, executor integrations.Executor, g *graph) {
					same(t, notSent(test.diagnostic, test.kind, code), send(t, executor, sendRequest()))
					assert.Equal(t, []string{sendMarketing}, g.calls())
				})
			})
		}
	}
}

// A 429 says the request was not taken, whatever its body is.
func TestSendIsThrottledByABare429(t *testing.T) {
	each(t, fixed(reply{status: 429, body: `slow down`}), func(t *testing.T, executor integrations.Executor, g *graph) {
		same(t, notSent(v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED, 0), send(t, executor, sendRequest()))
		assert.Equal(t, []string{sendMarketing}, g.calls())
	})
}

func TestSendLeavesAcceptanceUnknown(t *testing.T) {
	for name, test := range map[string]struct {
		reply reply
		want  v1.Diagnostic
	}{
		"server error":       {refusal(503, 2), v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"server error page":  {reply{status: 502, body: `<html>`}, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"request timeout":    {refusal(408, 2), v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"not Meta's error":   {reply{status: 401, body: `nope`}, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"redirect":           {reply{status: 307}, v1.Diagnostic_DIAGNOSTIC_UNEXPECTED_PROVIDER_STATUS},
		"garbled acceptance": {reply{body: `{`}, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
		"no message":         {reply{body: `{"messages":[]}`}, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
		"no message id":      {reply{body: `{"messages":[{}]}`}, v1.Diagnostic_DIAGNOSTIC_INVALID_PROVIDER_RESPONSE},
		"lost response":      {reply{lost: true}, v1.Diagnostic_DIAGNOSTIC_PROVIDER_TRANSPORT},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(test.reply), func(t *testing.T, executor integrations.Executor, g *graph) {
				same(t, unconfirmed(test.want), send(t, executor, sendRequest()))
				// Neither a replay nor a redirect sends the message again.
				assert.Equal(t, []string{sendMarketing}, g.calls())
			})
		})
	}
}

// A message that found no connection was not taken, so the caller may send it later.
func TestASendThatFoundNoConnectionIsRefused(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	registry := executor.NewRegistry()
	require.NoError(t, registry.Register(meta.New(nil, closed.URL)))
	for mode, executor := range map[string]integrations.Executor{"embedded": registry, "grpc": integrationstest.Remote(t, registry)} {
		t.Run(mode, func(t *testing.T) {
			same(t, notSent(v1.Diagnostic_DIAGNOSTIC_TRANSPORT_FAILURE, v1.FailureKind_FAILURE_KIND_UNSPECIFIED, 0), send(t, executor, sendRequest()))
		})
	}
}

func TestSendRefusesInvalidRequestsBeforeAnyCall(t *testing.T) {
	const invalid, unusable = v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST, v1.Diagnostic_DIAGNOSTIC_INVALID_SETTINGS
	for name, test := range map[string]struct {
		want   v1.Diagnostic
		mutate func(*v1.SendWhatsAppRequest)
	}{
		"bad phone":         {invalid, func(r *v1.SendWhatsAppRequest) { r.To = "12025550101" }},
		"short phone":       {invalid, func(r *v1.SendWhatsAppRequest) { r.To = "+1202" }},
		"no template":       {invalid, func(r *v1.SendWhatsAppRequest) { r.Template = nil }},
		"no name":           {invalid, func(r *v1.SendWhatsAppRequest) { r.Template.Name = "" }},
		"no language":       {invalid, func(r *v1.SendWhatsAppRequest) { r.Template.Language = "" }},
		"no provider":       {invalid, func(r *v1.SendWhatsAppRequest) { r.Account.ProviderId = "" }},
		"no version":        {invalid, func(r *v1.SendWhatsAppRequest) { r.Account.SettingsVersion = 0 }},
		"http media":        {invalid, func(r *v1.SendWhatsAppRequest) { r.Template.GetHeaderMedia().Link = "http://example.com/a.png" }},
		"no media kind":     {invalid, func(r *v1.SendWhatsAppRequest) { r.Template.GetHeaderMedia().Kind = 0 }},
		"named and unnamed": {invalid, func(r *v1.SendWhatsAppRequest) { r.Template.BodyParameters[0].Name = "first_name" }},
		"not UTF-8":         {v1.Diagnostic_DIAGNOSTIC_INVALID_UTF8, func(r *v1.SendWhatsAppRequest) { r.Template.BodyParameters[0].Text = "\xff" }},
		"no token":          {unusable, func(r *v1.SendWhatsAppRequest) { r.Account = account(without(credentials, "accessToken")) }},
		"no number":         {unusable, func(r *v1.SendWhatsAppRequest) { r.Settings = without(settings, "phoneNumberId") }},
		// The number and its Messaging account are whole, but where version 1 had them.
		"number of the account": {unusable, func(r *v1.SendWhatsAppRequest) {
			saved := with(credentials, "phoneNumberId", numberID)
			r.Account, r.Settings = account(with(saved, "messagingAccountId", messagingAccountID)), nil
		}},
		"number with a path": {unusable, func(r *v1.SendWhatsAppRequest) { r.Settings = with(settings, "phoneNumberId", "1/messages") }},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, fixed(taken), func(t *testing.T, executor integrations.Executor, g *graph) {
				message := sendRequest()
				test.mutate(message)
				same(t, notSent(test.want, v1.FailureKind_FAILURE_KIND_VALIDATION, 0), send(t, executor, message))
				assert.Empty(t, g.calls())
			})
		})
	}
}
