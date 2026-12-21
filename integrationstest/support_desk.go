package integrationstest

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const SupportDeskProviderID = "fixture-support-desk"

const supportDeskSignatureHeader = "X-Desk-Signature"

// SupportDesk is a test Data source whose callbacks carry all their facts.
type SupportDesk struct{}

func (SupportDesk) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: SupportDeskProviderID, DisplayName: "Example Support Desk", SettingsVersion: 1,
		DataSource: &v1.DataSourceDefinition{ReceiveEvents: &v1.EventReception{
			Mode:               v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT,
			RequestHeaders:     []string{supportDeskSignatureHeader},
			SettingsSchemaJson: `{"type":"object","additionalProperties":false,"properties":{"secret":{"type":"string","title":"Signing secret","minLength":1,"maxLength":256,"writeOnly":true}},"required":["secret"]}`,
		}},
		SetupSections: []*v1.SetupSection{{Title: "Ticket notifications", Body: "Register the receiving address in the support desk and enter its signing secret."}},
	}
}

type supportDeskTicket struct {
	ID     string `json:"delivery_id"`
	Person string `json:"person"`
	Ticket string `json:"ticket"`
	Batch  bool   `json:"batch,omitempty"`
}

func (SupportDesk) VerifyCallback(_ context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	refuse := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}
	var signature []byte
	for _, header := range req.GetHeaders() {
		if strings.EqualFold(header.GetName(), supportDeskSignatureHeader) {
			if signature != nil || len(header.GetValues()) != 1 {
				return refuse, nil
			}
			signature = header.GetValues()[0]
		}
	}
	secret := req.GetSettings()["secret"]
	address, err := url.Parse(req.GetUrl())
	if err != nil || secret == "" || !hmac.Equal(signature, supportDeskSignature(secret, req.GetMethod(), address.RawQuery, req.GetBody())) {
		return refuse, nil
	}
	result := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	switch req.GetMethod() {
	case http.MethodGet:
		challenge := address.Query().Get("challenge")
		if challenge == "" || len(challenge) > 256 {
			return result, nil
		}
		result.Result = &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{
			ContentType: "text/plain", Body: []byte(challenge),
		}}
	case http.MethodPost:
		var ticket supportDeskTicket
		if err := json.Unmarshal(req.GetBody(), &ticket); err != nil || ticket.ID == "" || ticket.Ticket == "" || ticket.Person == "" {
			return result, nil
		}
		properties, err := json.Marshal(map[string]string{"ticket": ticket.Ticket})
		if err != nil {
			return nil, err
		}
		track := &v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, UserId: ticket.Person, MessageId: ticket.ID,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: "Ticket Closed", PropertiesJson: properties,
			}},
		}
		operations := []*v1.EventSourceResult{track}
		if ticket.Batch {
			track.UserId = ""
			operations = []*v1.EventSourceResult{
				{
					Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: ticket.ID, UserId: ticket.Person,
					Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{}},
				},
				track,
				{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: "unsupported change"}}},
				{Operation: &v1.EventSourceResult_Refusal{Refusal: &v1.EventSourceRefusal{Reason: "incomplete change"}}},
				{
					Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: ticket.ID,
					Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: "Order Completed"}},
				},
				{
					Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: ticket.ID,
					Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
						Action: "Ticket Reopened", PropertiesJson: properties,
					}},
				},
				{Operation: &v1.EventSourceResult_Order{Order: &v1.Order{}}},
			}
		}
		result.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			DeliveryId: ticket.ID, Operations: operations,
		}}
		result.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusNoContent}
	default:
		return result, nil
	}
	result.Outcome = v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED
	return result, nil
}

// SupportDeskClosure supplies the request material sent by the fixture.
func SupportDeskClosure(secret, deliveryID, person, ticket string) *v1.VerifyCallbackRequest {
	body, _ := json.Marshal(supportDeskTicket{ID: deliveryID, Person: person, Ticket: ticket})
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
		ProviderId: SupportDeskProviderID, Method: method, Url: address.String(), Body: body,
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
