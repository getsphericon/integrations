package smtp

import (
	"bytes"
	"cmp"
	"crypto/md5"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	unisenderGoHeader = "X-UNISENDER-GO"
	// The metadata keys that carry a message's Message-ID and origin through to its events.
	unisenderGoMessageID = "sphericon_message_id"
	unisenderGoOrigin    = "sphericon_origin"
)

// unisenderGoOptions is the value of the header: what every message asks of Unisender Go, which is no
// unsubscribe block, no tracking and the MIME To kept as written, with the metadata its events give back
// (https://godocs.unisender.ru/smtp-api).
func unisenderGoOptions(metadata map[string]string) string {
	// Strings and numbers can always be encoded.
	value, _ := json.Marshal(struct {
		SkipUnsubscribe int               `json:"skip_unsubscribe"`
		TrackLinks      int               `json:"track_links"`
		TrackRead       int               `json:"track_read"`
		Strict          bool              `json:"strict"`
		Metadata        map[string]string `json:"global_metadata,omitempty"`
	}{SkipUnsubscribe: 1, Strict: true, Metadata: metadata})
	return string(value)
}

var unisenderGoPresent = regexp.MustCompile(`(?im)^` + unisenderGoHeader + `[ \t]*:`)

// withUnisenderGoSettings adds the header to a message that has none, since a caller adds it only
// for a sender whose callbacks it reads. The rest of the message is left as it is.
func withUnisenderGoSettings(mime []byte) []byte {
	head, _, _ := bytes.Cut(mime, []byte("\r\n\r\n"))
	if unisenderGoPresent.Match(head) {
		return mime
	}
	return slices.Concat([]byte(unisenderGoHeader+": "+unisenderGoOptions(nil)+"\r\n"), mime)
}

type unisenderGoEvent struct {
	Name string `json:"event_name"`
	Data struct {
		JobID    string         `json:"job_id"`
		Metadata map[string]any `json:"metadata"`
		Email    string         `json:"email"`
		Status   string         `json:"status"`
		Time     string         `json:"event_time"`
		Delivery struct {
			Status   string `json:"delivery_status"`
			Response string `json:"destination_response"`
		} `json:"delivery_info"`
	} `json:"event_data"`
}

// Unisender Go signs a callback with the MD5 of its body, read with the API key in the place of the
// signature itself (https://godocs.unisender.ru/web-api-ref#callback-format).
func verifyUnisenderGo(req *v1.VerifyCallbackRequest) *v1.VerifyCallbackResponse {
	// webhook/set asks the address with an unsigned GET before it saves it
	// (https://godocs.unisender.ru/web-api-ref#webhook-set).
	if req.GetMethod() == http.MethodGet {
		out := feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
		out.Result = &v1.VerifyCallbackResponse_Challenge{Challenge: &v1.CallbackChallenge{StatusCode: http.StatusOK}}
		return out
	}
	if !json.Valid(req.GetBody()) {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED)
	}
	var body struct {
		Auth  string `json:"auth"`
		Users []struct {
			Events []json.RawMessage `json:"events"`
		} `json:"events_by_user"`
	}
	// A body of another shape is refused for its signature first.
	err := json.Unmarshal(req.GetBody(), &body)
	credentials := req.GetAccount().GetCredentials().GetValues()
	signed := func(key string) int {
		if key == "" || len(body.Auth) != hex.EncodedLen(md5.Size) {
			return 0
		}
		sum := md5.Sum(bytes.Replace(req.GetBody(), []byte(body.Auth), []byte(key), 1))
		return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(body.Auth))
	}
	if signed(credentials["apiKey"])|signed(credentials["previousApiKey"]) != 1 {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC)
	}
	if err != nil || body.Users == nil {
		return feedbackOutcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNREADABLE)
	}
	var events []json.RawMessage
	for _, user := range body.Users {
		events = slices.Concat(events, user.Events)
	}
	return batchFeedback(events, unisenderGoNotice)
}

// unisenderGoNotice reads one event; a nil notice stands for one with nothing to report, as a spam
// block of a server, an open or a click.
func unisenderGoNotice(raw json.RawMessage) (*v1.DeliveryNotice, bool) {
	var event unisenderGoEvent
	if err := json.Unmarshal(raw, &event); err != nil || event.Name == "" {
		return nil, false
	}
	if event.Name != "transactional_email_status" {
		return nil, true
	}
	data := event.Data
	details := &v1.EmailDeliveryDetails{Reason: cmp.Or(data.Delivery.Response, data.Delivery.Status)}
	if match := replyStatus.FindStringSubmatch(data.Delivery.Response); match != nil {
		details.EnhancedStatusCode = match[1]
	}
	n := &v1.DeliveryNotice{Destination: data.Email, Email: details}
	switch data.Status {
	case "delivered":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED
	case "soft_bounced":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DELAYED
	case "spam":
		n.Status = v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT
	case "hard_bounced":
		switch status := data.Delivery.Status; {
		// Unisender Go did not send these, or lost them.
		case status == "err_unsubscribed", status == "err_unreachable", status == "err_skip_letter",
			status == "err_spam_skipped", status == "err_spam_removed", status == "err_lost",
			status == "err_internal", status == "not_sent", strings.HasPrefix(status, "skip_"):
			n.Status = v1.DeliveryStatus_DELIVERY_STATUS_DROPPED
		default:
			n.Status = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED
			details.HardBounce = status == "err_user_unknown" || status == "err_user_inactive" ||
				status == "err_mailbox_discarded"
		}
	default:
		return nil, data.Status != ""
	}
	id, _ := data.Metadata[unisenderGoMessageID].(string)
	n.MessageId = bracketedID(id)
	details.TestSend = data.Metadata[unisenderGoOrigin] == "test"
	// Unisender Go gives an event no id, so it is named by what a retry repeats.
	sum := sha256.Sum256([]byte(strings.Join([]string{data.JobID, data.Email, data.Status, data.Time}, "\n")))
	n.EventId = hex.EncodeToString(sum[:])
	return n, data.Time != "" && addressed(n)
}
