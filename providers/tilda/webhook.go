package tilda

import (
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
)

const (
	action   = "Form Submitted"
	maxEmail = 254
	maxName  = 200
	maxPhone = 32
)

var (
	// The number of a lead, such as 467251:8442970, and of the form's block, such as form48844953.
	leadID = regexp.MustCompile(`^[0-9A-Za-z_:-]{1,64}$`)
	formID = regexp.MustCompile(`^[0-9A-Za-z_-]{1,64}$`)
)

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// taken is the answer Tilda asks for, which it waits five seconds for.
func taken() *v1.CallbackChallenge {
	return &v1.CallbackChallenge{StatusCode: http.StatusOK, Body: []byte("ok"), ContentType: "text/plain"}
}

func verified(events *v1.BusinessEvents) *v1.VerifyCallbackResponse {
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: events}
	reply.Acknowledgement = taken()
	return reply
}

func form(req *v1.VerifyCallbackRequest) (url.Values, bool) {
	for _, header := range req.GetHeaders() {
		if !strings.EqualFold(header.GetName(), "Content-Type") {
			continue
		}
		for _, value := range header.GetValues() {
			if kind, _, err := mime.ParseMediaType(string(value)); err != nil || kind != "application/x-www-form-urlencoded" {
				return nil, false
			}
		}
	}
	values, err := url.ParseQuery(string(req.GetBody()))
	return values, err == nil && len(values) != 0
}

// named is the one value of the fields of a name, in any case of its letters, and how many there are.
func named(values url.Values, names ...string) (string, int) {
	var found []string
	for name, sent := range values {
		if !slices.ContainsFunc(names, func(n string) bool { return strings.EqualFold(n, name) }) {
			continue
		}
		for _, value := range sent {
			value = strings.TrimSpace(value)
			if value != "" && !slices.ContainsFunc(found, func(f string) bool { return strings.EqualFold(f, value) }) {
				found = append(found, value)
			}
		}
	}
	if len(found) != 1 {
		return "", len(found)
	}
	return found[0], 1
}

func cut(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	return string([]rune(value)[:limit])
}

// VerifyCallback reads one submission that carries the Member's key. Tilda says nothing of what a
// field is, so no field but the person's own is read: any of them may be text they typed. An order of
// the cart is a submission like any other, since nothing tells whether it was paid.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	values, ok := form(req)
	if req.GetMethod() != http.MethodPost || !ok {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	key, sent := req.GetSettings()[keySetting], values.Get(keySetting)
	authentic := key != "" && subtle.ConstantTimeCompare([]byte(sent), []byte(key)) == 1
	// Tilda posts test=test when the address is saved and takes it only with a 200. It holds nothing
	// to act on, so it is taken without the key too, and refused with a wrong one.
	if values.Get("test") == "test" && (len(values) == 1 || len(values) == 2 && authentic) {
		// Without events a caller takes a verified answer only as a challenge.
		reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
		reply.Result = &v1.VerifyCallbackResponse_Challenge{Challenge: taken()}
		return reply, nil
	}
	if !authentic {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	lead, block := values.Get("tranid"), values.Get("formid")
	if !leadID.MatchString(lead) || !formID.MatchString(block) {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	id := "submission:" + block + ":" + lead
	email, addresses := named(values, "email", "e-mail")
	if addresses != 1 || !strings.Contains(email, "@") || len(email) > maxEmail {
		return verified(&v1.BusinessEvents{DeliveryId: id, Operations: []*v1.EventSourceResult{{
			Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: "the submission has no one email address"}},
		}}}), nil
	}
	traits := map[string]string{"email": email}
	if name, _ := named(values, "name"); name != "" {
		first, last, _ := strings.Cut(name, " ")
		traits["firstName"] = cut(first, maxName)
		if last = strings.TrimSpace(last); last != "" {
			traits["lastName"] = cut(last, maxName)
		}
	}
	if phone, _ := named(values, "phone"); phone != "" {
		traits["phone"] = cut(phonenumber.PickRegional(phone), maxPhone)
	}
	claim, claimErr := json.Marshal(traits)
	properties, propertiesErr := json.Marshal(map[string]string{"formId": block, "responseId": lead})
	if cmp.Or(claimErr, propertiesErr) != nil {
		return nil, errResponse
	}
	// Tilda sends no time of a submission, so the caller takes that of its receipt.
	return verified(&v1.BusinessEvents{DeliveryId: id, Operations: []*v1.EventSourceResult{
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, Email: email,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, Email: email,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: properties}},
		},
	}}), nil
}
