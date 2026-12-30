package integrationstest

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/callbackkit"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
)

const SupportDeskProviderID = "fixture-support-desk"

const supportDeskSignatureHeader = "X-Desk-Signature"

// SupportDesk is a test Data source whose callbacks carry all their facts.
type SupportDesk struct{}

func (d SupportDesk) Provider() integrations.Provider {
	return integrations.Provider{Manifest: d.Manifest(), Callbacks: d}
}

func (SupportDesk) Manifest() *v1.ProviderManifest {
	return supportDeskAdapter.Provider().Manifest
}

func (SupportDesk) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	reply, err := supportDeskAdapter.VerifyCallback(ctx, req)
	if err != nil || reply.GetBusinessEvents() == nil {
		return reply, err
	}
	var submission supportDeskTicket
	if json.Unmarshal(req.GetBody(), &submission) != nil || submission.Email == "" || len(reply.GetBusinessEvents().GetOperations()) != 1 {
		return reply, nil
	}
	for _, question := range supportDeskConsentForm.GetQuestions() {
		if question.GetId() != submission.Question {
			continue
		}
		event := reply.GetBusinessEvents().GetOperations()[0]
		event.Email = submission.Email
		event.GetTrack().Action = "Ticket Form Submitted"
		event.GetTrack().ConsentSubmission = &v1.ConsentSubmission{
			FormId: supportDeskConsentForm.GetId(),
			Answers: []*v1.ConsentAnswer{{
				QuestionId: question.GetId(), Ticked: submission.Ticked, Wording: question.GetWording(),
				Required: question.GetRequired(), Brand: "Example Support",
			}},
		}
		break
	}
	return reply, nil
}

var supportDeskConsentForm = &v1.ConsentForm{
	Id: "ticket-form", DisplayName: "Ticket form",
	Questions: []*v1.ConsentQuestion{
		{Id: "news", Wording: "Send me product news"},
		{Id: "offers", Wording: "Send me offers"},
		{Id: "required", Wording: "I agree to receive updates", Required: true},
	},
}

var supportDeskAdapter = callbackkit.Adapter{
	Manifest: &v1.ProviderManifest{
		ProviderId: SupportDeskProviderID, DisplayName: "Example Support Desk", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		DataSource: &v1.DataSourceDefinition{ReceiveEvents: &v1.EventReception{
			ConsentForms:       []*v1.ConsentForm{supportDeskConsentForm},
			SettingsSchemaJson: `{"type":"object","additionalProperties":false,"properties":{"secret":{"type":"string","title":"Signing secret","minLength":1,"maxLength":256,"writeOnly":true}},"required":["secret"]}`,
		}},
		SetupSections: []*v1.SetupSection{{Title: "Ticket notifications", Body: "Register the receiving address in the support desk and enter its signing secret."}},
	},
	Signature:      webhookhmac.Scheme{SignatureHeader: supportDeskSignatureHeader, Input: webhookhmac.MethodQueryAndBody},
	SecretSetting:  "secret",
	ChallengeQuery: "challenge",
	Mapping: callbackkit.Mapping{
		DeliveryID: callbackkit.Field{"delivery_id"},
		Required:   []callbackkit.Field{{"person"}, {"ticket"}},
		Operations: []callbackkit.Operation{{
			Result: supportDeskTrack("Ticket Closed"), UserID: callbackkit.Field{"person"}, Email: callbackkit.Field{"email"},
			Properties: map[string]callbackkit.Field{"ticket": {"ticket"}},
		}},
		Variants: []callbackkit.Variant{{
			Field: callbackkit.Field{"batch"}, Equals: json.RawMessage("true"),
			Operations: []callbackkit.Operation{
				{Result: &v1.EventSourceResult{
					Call:      v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY,
					Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
				}, UserID: callbackkit.Field{"person"}},
				{Result: supportDeskTrack("Ticket Closed"), Properties: map[string]callbackkit.Field{"ticket": {"ticket"}}},
				{Result: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: "unsupported change"}}}},
				{Result: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{Reason: "incomplete change"}}}},
				{Result: supportDeskTrack("Order Completed")},
				{Result: supportDeskTrack("Ticket Reopened"), Properties: map[string]callbackkit.Field{"ticket": {"ticket"}}},
				{Result: &v1.EventSourceResult{Operation: &v1.EventSourceResult_Order{Order: &v1.Order{UpdatedAt: "2026-01-01T00:00:00Z"}}}},
			},
		}},
	},
}

func supportDeskTrack(action string) *v1.EventSourceResult {
	return &v1.EventSourceResult{
		Call:      v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK,
		Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action}},
	}
}

type supportDeskTicket struct {
	ID       string `json:"delivery_id"`
	Person   string `json:"person"`
	Ticket   string `json:"ticket"`
	Batch    bool   `json:"batch,omitempty"`
	Email    string `json:"email,omitempty"`
	Question string `json:"question,omitempty"`
	Ticked   bool   `json:"ticked,omitempty"`
}

// SupportDeskClosure supplies the request material sent by the fixture.
func SupportDeskClosure(secret, deliveryID, person, ticket string) *v1.VerifyCallbackRequest {
	body, _ := json.Marshal(supportDeskTicket{ID: deliveryID, Person: person, Ticket: ticket})
	return supportDeskRequest(secret, http.MethodPost, "", body)
}

// SupportDeskClosureWithEmail supplies a signed ticket closure that names the person's email.
func SupportDeskClosureWithEmail(secret, deliveryID, person, ticket, email string) *v1.VerifyCallbackRequest {
	body, _ := json.Marshal(supportDeskTicket{ID: deliveryID, Person: person, Ticket: ticket, Email: email})
	return supportDeskRequest(secret, http.MethodPost, "", body)
}

// SupportDeskConsentSubmission supplies a person's answer to a native form question.
func SupportDeskConsentSubmission(secret, deliveryID, person, email, question string, ticked bool) *v1.VerifyCallbackRequest {
	body, _ := json.Marshal(supportDeskTicket{
		ID: deliveryID, Person: person, Ticket: "42", Email: email, Question: question, Ticked: ticked,
	})
	return supportDeskRequest(secret, http.MethodPost, "", body)
}

// SupportDeskBatch supplies a delivery containing identity, ticket actions and mixed outcomes.
func SupportDeskBatch(secret, deliveryID, person, ticket string) *v1.VerifyCallbackRequest {
	body, _ := json.Marshal(supportDeskTicket{ID: deliveryID, Person: person, Ticket: ticket, Batch: true})
	return supportDeskRequest(secret, http.MethodPost, "", body)
}

// SupportDeskChallenge supplies the request material for a verification challenge.
func SupportDeskChallenge(secret, challenge string) *v1.VerifyCallbackRequest {
	query := url.Values{"challenge": {challenge}}
	return supportDeskRequest(secret, http.MethodGet, query.Encode(), nil)
}

func supportDeskRequest(secret, method, query string, body []byte) *v1.VerifyCallbackRequest {
	address := url.URL{Scheme: "https", Host: "example.com", Path: "/receive", RawQuery: query}
	return &v1.VerifyCallbackRequest{
		Account: &v1.Account{ProviderId: SupportDeskProviderID, SettingsVersion: 1}, Method: method, Url: address.String(), Body: body,
		Headers:  []*v1.CallbackHeader{{Name: supportDeskSignatureHeader, Values: [][]byte{supportDeskSignature(secret, method, query, body)}}},
		Settings: map[string]string{"secret": secret},
	}
}

func supportDeskSignature(secret, method, query string, body []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(method + "\n" + query + "\n"))
	_, _ = mac.Write(body)
	return []byte(hex.EncodeToString(mac.Sum(nil)))
}
