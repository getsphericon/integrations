package sesfeedback

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/proto"
)

// event is the SES event an SNS notification carries as its Message, as either naming of SES
// delivers it: notificationType for identity notifications, eventType for configuration-set event
// publishing.
type event struct {
	NotificationType string `json:"notificationType"`
	EventType        string `json:"eventType"`
	Mail             struct {
		Source      string              `json:"source"`
		MessageID   string              `json:"messageId"`
		Destination []string            `json:"destination"`
		Tags        map[string][]string `json:"tags"`
		Headers     []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"headers"`
	} `json:"mail"`
	Bounce struct {
		BounceType        string `json:"bounceType"`
		BounceSubType     string `json:"bounceSubType"`
		BouncedRecipients []struct {
			EmailAddress   string  `json:"emailAddress"`
			DiagnosticCode *string `json:"diagnosticCode"`
			Status         *string `json:"status"`
		} `json:"bouncedRecipients"`
	} `json:"bounce"`
	Complaint struct {
		ComplainedRecipients []struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"complainedRecipients"`
	} `json:"complaint"`
	Delivery struct {
		Recipients []string `json:"recipients"`
	} `json:"delivery"`
	DeliveryDelay struct {
		DelayType         string `json:"delayType"`
		DelayedRecipients []struct {
			EmailAddress   string  `json:"emailAddress"`
			DiagnosticCode *string `json:"diagnosticCode"`
		} `json:"delayedRecipients"`
	} `json:"deliveryDelay"`
	Reject struct {
		Reason *string `json:"reason"`
	} `json:"reject"`
	Failure struct {
		ErrorMessage *string `json:"errorMessage"`
	} `json:"failure"`
}

// kind is the naming of the event's type either field gives.
func (e *event) kind() string {
	if e.NotificationType != "" {
		return e.NotificationType
	}
	return e.EventType
}

// transientStatus is the enhanced status code a Transient bounce's sub-type implies when its
// recipient carries none.
var transientStatus = map[string]string{
	"MailboxFull": "4.2.2", "MessageTooLarge": "4.3.4", "ContentRejected": "4.6.0", "AttachmentRejected": "4.6.0",
}

// sourceDomain matches the domain of the address a mail was sent from, written `Name <a@b>` or
// `a@b`.
var (
	sourceNamed = regexp.MustCompile(`<[^<>@\s]+@([^<>\s]+)>\s*$`)
	sourceBare  = regexp.MustCompile(`^\s*[^<>@\s]+@([^<>\s]+)\s*$`)
)

func sourceDomain(source string) string {
	if m := sourceNamed.FindStringSubmatch(source); m != nil {
		return m[1]
	}
	if m := sourceBare.FindStringSubmatch(source); m != nil {
		return m[1]
	}
	return ""
}

// testSend reports whether the event says the mail was a Test send: its origin is carried by a tag
// or a header of the message.
func (e *event) testSend() bool {
	if slices.Contains(e.Mail.Tags["sphericon-origin"], "test") {
		return true
	}
	for _, h := range e.Mail.Headers {
		if strings.EqualFold(h.Name, "x-sphericon-origin") && h.Value == "test" {
			return true
		}
	}
	return false
}

// readEvent turns the SES event in raw into one Delivery notice per recipient, each under the
// event's id (a redelivery dedupes on it and the Destination). Bounce, Complaint, Delivery,
// DeliveryDelay, Reject and Rendering Failure carry facts; Send, Open, Click, Subscription and any
// other type are acknowledged and record nothing.
func readEvent(eventID string, raw []byte) (*v1.VerifyCallbackResponse, error) {
	var e event
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, errUnreadable
	}
	base := &v1.DeliveryNotice{
		EventId: eventID, MessageId: e.Mail.MessageID,
		Email: &v1.EmailDeliveryDetails{TestSend: e.testSend(), SendingDomain: sourceDomain(e.Mail.Source)},
	}
	b := &noticeBuilder{}
	add := func(kind v1.DeliveryStatus, address, reason string) error {
		if strings.Join(strings.Fields(address), "") == "" {
			return nil // a blank recipient is skipped
		}
		n := proto.CloneOf(base)
		n.Status, n.Destination, n.Email.Reason = kind, address, reason
		return b.Notice(n)
	}
	if err := e.collect(base, add, b); err != nil {
		return nil, err
	}
	response := &v1.VerifyCallbackResponse{Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED}
	if len(b.notices) != 0 {
		response.Result = &v1.VerifyCallbackResponse_Notices{Notices: &v1.DeliveryNotices{Notices: b.notices}}
	}
	return response, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// collect adds the notices of the event by its kind: one per recipient the kind names.
func (e *event) collect(base *v1.DeliveryNotice, add func(v1.DeliveryStatus, string, string) error, b *noticeBuilder) error {
	switch e.kind() {
	case "Bounce":
		return e.collectBounce(base, add, b)
	case "Complaint":
		for _, r := range e.Complaint.ComplainedRecipients {
			if err := add(v1.DeliveryStatus_DELIVERY_STATUS_COMPLAINT, r.EmailAddress, ""); err != nil {
				return err
			}
		}
	case "Delivery":
		for _, r := range e.Delivery.Recipients {
			if err := add(v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED, r, ""); err != nil {
				return err
			}
		}
	case "DeliveryDelay":
		for _, r := range e.DeliveryDelay.DelayedRecipients {
			reason := e.DeliveryDelay.DelayType
			if r.DiagnosticCode != nil {
				reason = *r.DiagnosticCode
			}
			if err := add(v1.DeliveryStatus_DELIVERY_STATUS_DELAYED, r.EmailAddress, reason); err != nil {
				return err
			}
		}
	case "Reject":
		for _, r := range e.Mail.Destination {
			if err := add(v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, r, deref(e.Reject.Reason)); err != nil {
				return err
			}
		}
	case "Rendering Failure":
		for _, r := range e.Mail.Destination {
			if err := add(v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, r, deref(e.Failure.ErrorMessage)); err != nil {
				return err
			}
		}
	}
	return nil
}

// suppressionListSubtypes are the sub-types of a Permanent bounce that SES reports when it refused
// a send to an address on its own suppression list without attempting it (ADR 0267).
var suppressionListSubtypes = []string{"OnAccountSuppressionList", "OnTenantSuppressionList", "Suppressed"}

// collectBounce adds a notice per recipient: a Permanent bounce from SES's own suppression list is a
// drop, any other permanent bounce is hard, and a transient bounce's status falls back to the one
// its subtype implies.
func (e *event) collectBounce(base *v1.DeliveryNotice, add func(v1.DeliveryStatus, string, string) error, b *noticeBuilder) error {
	if e.Bounce.BounceType == "Permanent" && slices.Contains(suppressionListSubtypes, e.Bounce.BounceSubType) {
		for _, r := range e.Bounce.BouncedRecipients {
			if err := add(v1.DeliveryStatus_DELIVERY_STATUS_DROPPED, r.EmailAddress, deref(r.DiagnosticCode)); err != nil {
				return err
			}
		}
		return nil
	}
	hard := e.Bounce.BounceType == "Permanent"
	fallback := ""
	if e.Bounce.BounceType == "Transient" {
		fallback = transientStatus[e.Bounce.BounceSubType]
	}
	for _, r := range e.Bounce.BouncedRecipients {
		if strings.Join(strings.Fields(r.EmailAddress), "") == "" {
			continue
		}
		n := proto.CloneOf(base)
		n.Status, n.Destination, n.Email.HardBounce = v1.DeliveryStatus_DELIVERY_STATUS_BOUNCED, r.EmailAddress, hard
		n.Email.Reason = deref(r.DiagnosticCode)
		n.Email.EnhancedStatusCode = fallback
		if r.Status != nil && *r.Status != "" {
			n.Email.EnhancedStatusCode = *r.Status
		}
		if err := b.Notice(n); err != nil {
			return err
		}
	}
	return nil
}
