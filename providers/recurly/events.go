package recurly

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/billing"
	"github.com/getsphericon/integrations/webhookhmac"
)

const (
	signatureHeader = "recurly-signature"
	// signatureTolerance is the one Recurly's libraries use.
	signatureTolerance = 5 * time.Minute

	subscriptionObject = "subscription"
	invoiceObject      = "invoice"
	// chargeInvoiceObject is what a site with credit invoices, every site created since May 2018, calls
	// the invoices that charge.
	chargeInvoiceObject = "charge_invoice"
	paymentObject       = "payment"
)

var signature = webhookhmac.Combined{
	SignatureHeader: signatureHeader, PairSeparator: ",", Delimiter: ".", Leading: true, Milliseconds: true,
	Tolerance: signatureTolerance,
}

// kinds are the events read, by object and type, with what each is reported as.
var kinds = map[string]string{
	"subscription.created":                             billing.Started,
	"subscription.updated":                             billing.Changed,
	"subscription.reactivated":                         billing.Changed,
	"subscription.canceled":                            billing.Cancellation,
	"subscription.expired":                             billing.Canceled,
	"subscription.renewal.subscription_trial_expiring": billing.TrialEnding,
	"charge_invoice.paid":                              billing.Paid,
	// The same of an invoice issued before the site had credit invoices.
	"invoice.closed": billing.Paid,
	"payment.failed": billing.Failed,
}

type event struct {
	Object string          `json:"object_type"`
	Type   string          `json:"event_type"`
	Time   string          `json:"event_time"`
	UUID   string          `json:"uuid"`
	Number json.RawMessage `json:"invoice_number"`
}

// VerifyCallback reads a JSON webhook. It names no more than the object, which is read when the
// reference is resolved.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !signature.Verify(req, req.GetSettings()[secretSetting], time.Now()) {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	var delivered event
	if req.GetMethod() != http.MethodPost || json.Unmarshal(req.GetBody(), &delivered) != nil {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	kind, handled := kinds[delivered.Object+"."+delivered.Type]
	if !handled {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	at, err := time.Parse(time.RFC3339, delivered.Time)
	object, read := delivered.UUID, delivered.Object
	if read == chargeInvoiceObject {
		read = invoiceObject
	}
	if read == invoiceObject {
		object = strings.Trim(string(delivered.Number), `"`)
	}
	if err != nil || !identifier.MatchString(object) || object == "null" {
		return billing.Outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	// A fact that happens once is identified by its object, and another by its object and time. The id
	// of a webhook is no help: every event of one object carries the same.
	id := kind + ":" + object
	switch kind {
	case billing.Changed, billing.Cancellation, billing.TrialEnding, billing.Failed:
		id += ":" + at.UTC().Format(time.RFC3339Nano)
	}
	return billing.Verified(kind, object, billing.Facts{ID: id, At: at.UTC(), Read: map[string]string{"type": read}})
}
