package smsru

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// SMS.ru takes a callback as received only when the answer is this.
const acknowledged = "100"

const (
	// batch is the most messages one sms/status request takes.
	batch = 100
	// notFound is the status code of a message the account does not have.
	notFound = -1
)

// VerifyCallback reads the statuses of the messages a callback names. SMS.ru signs nothing, so the
// callback gives only ids, and each status is read from the account with its key: a forged
// callback can report nothing that the account does not say. While a named message is not settled at
// the account, what is final is returned without the acknowledgement: "100" would tell SMS.ru that
// its report was taken.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := req.GetAccount().GetCredentials().GetValues()["apiId"]
	if !apiID.MatchString(key) {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}
	ids, ok := finalIDs(req)
	if !ok {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}, nil
	}

	var notices []*v1.DeliveryNotice
	settled := true
	for chunk := range slices.Chunk(ids, batch) {
		var response struct {
			verdict
			SMS map[string]verdict `json:"sms"`
		}
		answer, err := a.call(ctx, key, "/sms/status", url.Values{"sms_id": {strings.Join(chunk, ",")}}, &response)
		if err != nil {
			return nil, err
		}
		// Without the statuses the callback is not acknowledged, so that SMS.ru sends it again.
		if answer.Issue != nil || response.Status != "OK" || response.SMS == nil {
			return nil, errResponse
		}
		for _, id := range chunk {
			message := response.SMS[id]
			var final *v1.DeliveryNotice
			if message.Status == "OK" {
				final = notice(id, message.Code)
			}
			switch {
			case final != nil:
				notices = append(notices, final)
			// A message the account does not have says nothing, now or later.
			case message.Code != notFound:
				settled = false
			}
		}
	}

	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	if settled {
		response.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK, Body: []byte(acknowledged), ContentType: "text/plain"}
	}
	if notices != nil {
		response.Result = &v1.VerifyCallbackResponse_Sms{Sms: &v1.SMSEvents{Notices: notices}}
	}
	return response, nil
}

// finalIDs are the ids of the messages the callback reports as delivered or failed. Each data field
// of its form holds lines: the kind of the event, the id of the message and its status code.
func finalIDs(req *v1.VerifyCallbackRequest) ([]string, bool) {
	if req.GetMethod() != http.MethodPost {
		return nil, false
	}
	form, err := url.ParseQuery(string(req.GetBody()))
	if err != nil {
		return nil, false
	}
	found := false
	ids := map[string]bool{}
	for name, values := range form {
		if name != "data" && !strings.HasPrefix(name, "data[") {
			continue
		}
		found = true
		for _, entry := range values {
			lines := strings.Split(strings.ReplaceAll(entry, "\r", ""), "\n")
			if len(lines) < 3 || lines[0] != "sms_status" || !messageID.MatchString(lines[1]) {
				continue
			}
			// A progress status is not read back: nothing is reported for it.
			if code, err := strconv.Atoi(lines[2]); err == nil && notice(lines[1], code) != nil {
				ids[lines[1]] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(ids)), found
}

// notice is what a status code says of a message, or nil when it is not final.
// https://sms.ru/api/status
func notice(id string, code int) *v1.DeliveryNotice {
	result := &v1.DeliveryNotice{EventId: id + "/" + strconv.Itoa(code), MessageId: id, Code: strconv.Itoa(code)}
	switch code {
	case 103:
		result.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case 104, 105, 106, 107, 108:
		result.Status = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
	case 150: // No route to the number.
		result.Status = v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED
		result.FailureKind = v1.FailureKind_FAILURE_KIND_DESTINATION
	default:
		return nil
	}
	return result
}
