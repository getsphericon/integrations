package smsc

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/hex"
	"hash"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// virtualSend is the error code SMSC puts on every message of an account in test mode.
const virtualSend = "200"

var (
	digits    = regexp.MustCompile(`^\+?[0-9]{3,15}$`)
	errorCode = regexp.MustCompile(`^[0-9]{1,5}$`)
)

// VerifyCallback reads the one address of an account, which gets delivery statuses, replies and
// confirmations of numbers by call. Each carries a hash of some of its fields and the callback
// secret, and no other field is covered. https://smsc.ru/api/http/miscellaneous/callback/
func (*Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	malformed := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED}
	if req.GetMethod() != http.MethodPost {
		return malformed, nil
	}
	form, err := url.ParseQuery(string(req.GetBody()))
	if err != nil {
		return malformed, nil
	}
	for _, values := range form {
		if len(values) != 1 {
			return malformed, nil
		}
	}

	_, reply := form["mes"]
	_, call := form["waitcall"]
	signed := []string{"id", "phone", "status"}
	switch {
	case reply:
		signed = []string{"phone", "mes", "to"}
	case call:
		signed = []string{"phone", "ts"}
	}
	signature, ok := validHash(form, signed, req.GetAccount().GetCredentials().GetValues()["callbackSecret"])
	if !ok {
		return &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC}, nil
	}

	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	// The hash leaves most of a body out, so the caller holds it to one body. Not that of a reply: two
	// equal replies from a number share a hash, and the second, a STOP maybe, would be refused.
	if !reply {
		response.SignedNonce = signature
	}
	events := &v1.SMSEvents{}
	phone := form.Get("phone")
	switch {
	case reply:
		id := form.Get("id")
		if !messageID.MatchString(id) || phone == "" || len(phone) > 64 {
			return malformed, nil
		}
		text := form.Get("mes")
		// SMSC writes windows-1251 unless the address asks for utf-8.
		if !utf8.ValidString(text) {
			if text, err = charmap.Windows1251.NewDecoder().String(text); err != nil {
				return malformed, nil
			}
		}
		events.Updates = []*v1.SMSUpdate{{EventId: "reply/" + id, MessageId: id, Destination: international(phone), Text: text}}
	case call:
		return response, nil
	default:
		// The address also gets statuses of the account's calls and messenger messages.
		switch form.Get("type") {
		case "", "0", "1", "2":
		default:
			return response, nil
		}
		id, status := form.Get("id"), form.Get("status")
		notice := notice(status, form.Get("err"))
		if notice == nil {
			return response, nil
		}
		if !messageID.MatchString(id) || !digits.MatchString(phone) {
			return malformed, nil
		}
		notice.MessageId, notice.EventId = id, id+"/"+status
		notice.Destination = international(phone)
		events.Notices = []*v1.DeliveryNotice{notice}
	}
	response.Result = &v1.VerifyCallbackResponse_Sms{Sms: events}
	return response, nil
}

// validHash checks the sha1 or md5 the handler address asked for: of the signed fields and the
// secret, joined by colons, over the bytes as they came. It returns the hash in small digits.
func validHash(form url.Values, signed []string, secret string) (string, bool) {
	var digest hash.Hash
	var given string
	switch {
	case form.Has("sha1"):
		digest, given = sha1.New(), form.Get("sha1")
	case form.Has("md5"):
		digest, given = md5.New(), form.Get("md5")
	default:
		return "", false
	}
	signature, err := hex.DecodeString(given)
	if err != nil || secret == "" {
		return "", false
	}
	parts := make([]string, 0, len(signed)+1)
	for _, name := range signed {
		parts = append(parts, form.Get(name))
	}
	_, _ = digest.Write([]byte(strings.Join(append(parts, secret), ":")))
	return hex.EncodeToString(signature), subtle.ConstantTimeCompare(digest.Sum(nil), signature) == 1
}

// international writes a number with the plus sign. A sender that is not a number is kept as it is,
// so that its reply is not lost.
func international(phone string) string {
	if digits.MatchString(phone) {
		return "+" + strings.TrimPrefix(phone, "+")
	}
	return phone
}

// notice is what a status says of a message, or nil when it says nothing final.
// https://smsc.ru/api/http/status_messages/statuses/
func notice(status, code string) *v1.DeliveryNotice {
	number, _ := strconv.Atoi(code)
	result := &v1.DeliveryNotice{Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED}
	if errorCode.MatchString(code) && code != "0" {
		result.Code = code
	}
	switch status {
	case "1", "4": // Delivered, and a link of a delivered message followed.
		// In test mode SMSC calls a message delivered that it never sent.
		if code != virtualSend {
			result.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
		}
		return result
	case "3", "20", "22", "23", "24", "25":
	default:
		return nil
	}
	// 245: SMSC got no status from the operator and cannot say whether the message arrived.
	if number == 245 {
		return nil
	}
	result.FailureKind = deliveryFailure(number)
	if result.GetFailureKind() == v1.FailureKind_FAILURE_KIND_UNSPECIFIED {
		switch status {
		case "22", "25":
			result.FailureKind = v1.FailureKind_FAILURE_KIND_DESTINATION
		case "24":
			result.FailureKind = v1.FailureKind_FAILURE_KIND_QUOTA
		}
	}
	return result
}

// deliveryFailure classifies the err of a status. Status 23 covers stop lists, duplicates, flood and
// filters alike, so none of it reads as an opt-out. err is not covered by the hash, so no value of it
// marks a number dead, not even 1, "no such subscriber": that would suppress the number.
// https://smsc.ru/api/http/status_messages/errors/
func deliveryFailure(code int) v1.FailureKind {
	switch code {
	case 1, 11, 13, 21, 219, 248, 249, 250, 252:
		return v1.FailureKind_FAILURE_KIND_DESTINATION
	case 238, 253:
		return v1.FailureKind_FAILURE_KIND_CONTENT
	case 239, 243, 244, 246, 254:
		return v1.FailureKind_FAILURE_KIND_PERMISSION
	case 247, 251:
		return v1.FailureKind_FAILURE_KIND_THROTTLED
	default:
		return v1.FailureKind_FAILURE_KIND_UNSPECIFIED
	}
}
