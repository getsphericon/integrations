package teachable

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
)

const (
	tokenParameter = "token"

	transactionKind = "transaction"
	enrollmentKind  = "enrollment"
	completionKind  = "completion"

	// The reads can be behind the webhooks, a new transaction by some minutes, so what is not there yet
	// is read again for this long. The caller's attempts end a little later.
	readDelay = 5 * time.Minute
)

// facts are what the callback said that the read needs.
type facts struct {
	At     time.Time `json:"t"`
	User   int64     `json:"u,omitempty"`
	Refund bool      `json:"f,omitempty"`
}

type event struct {
	Type     string
	Livemode *bool
	Created  string
	Object   struct {
		ID       int64
		UserID   int64 `json:"user_id"`
		CourseID int64 `json:"course_id"`
		Refunded int64 `json:"amount_refunded"`
	}
}

// VerifyCallback checks the token of the address, as Teachable documents no signature, and names the
// records the delivery is about. Nothing else of the body is trusted.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secret := req.GetSettings()[webhookToken]
	address, err := url.Parse(req.GetUrl())
	if secret == "" || err != nil || subtle.ConstantTimeCompare([]byte(address.Query().Get(tokenParameter)), []byte(secret)) != 1 {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	// A webhook sends one event, or a list of them when its JSON array setting is on. The events'
	// objects differ in shape, so each is read by itself.
	body := bytes.TrimSpace(req.GetBody())
	var items []json.RawMessage
	switch {
	case req.GetMethod() != http.MethodPost || !json.Valid(body):
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	case body[0] == '[':
		if json.Unmarshal(body, &items) != nil {
			return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
	default:
		items = []json.RawMessage{body}
	}
	var references []*v1.NotificationReference
	for _, item := range items {
		var kind struct {
			Type     string
			Livemode *bool
		}
		if json.Unmarshal(item, &kind) != nil || kind.Type == "" {
			return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		switch kind.Type {
		case "Transaction.created", "Transaction.refunded", "Enrollment.created", "Enrollment.completed":
		default:
			continue
		}
		if kind.Livemode != nil && !*kind.Livemode {
			continue
		}
		var e event
		if json.Unmarshal(item, &e) != nil {
			return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		reference, ok := e.reference()
		if !ok || len(references) == 1000 {
			return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		references = append(references, reference)
	}
	if len(references) == 0 {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	return &v1.VerifyCallbackResponse{
		Outcome: v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED,
		Result: &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{
			NotificationReferences: references,
		}},
	}, nil
}

func (e event) reference() (*v1.NotificationReference, bool) {
	object := e.Object
	if object.ID <= 0 || object.UserID <= 0 {
		return nil, false
	}
	at, dated := moment(e.Created)
	kept := facts{At: at}
	var kind, id, delivery string
	if strings.HasPrefix(e.Type, "Transaction.") {
		kind, id = transactionKind, strconv.FormatInt(object.ID, 10)
		// Each refund of a transaction changes what has been returned of it.
		delivery = kind + ":" + id + ":" + strconv.FormatInt(object.Refunded, 10)
		kept.User, kept.Refund = object.UserID, e.Type == "Transaction.refunded"
	} else {
		if object.CourseID <= 0 {
			return nil, false
		}
		id = strconv.FormatInt(object.CourseID, 10) + ":" + strconv.FormatInt(object.UserID, 10)
		if e.Type == "Enrollment.created" {
			kind, delivery = enrollmentKind, enrollmentKind+":"+strconv.FormatInt(object.ID, 10)
		} else {
			kind, delivery = completionKind, completionKind+":"+id
		}
		// A later event of the same enrollment is read even when an earlier one found nothing.
		if dated {
			delivery += ":" + strconv.FormatInt(at.Unix(), 10)
		}
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return nil, false
	}
	return &v1.NotificationReference{Kind: kind, Id: id, DeliveryId: delivery, Facts: encoded}, true
}
