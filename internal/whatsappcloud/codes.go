package whatsappcloud

import (
	"slices"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// Failure is what a Meta error code says of a send or a delivery.
type Failure struct {
	Diagnostic v1.Diagnostic
	Kind       v1.FailureKind
}

// Classify maps a Meta error code to its diagnostic and failure kind. It reports false for a code it
// does not know.
// https://developers.facebook.com/docs/whatsapp/cloud-api/support/error-codes
func Classify(code int) (Failure, bool) {
	var diagnostic v1.Diagnostic
	var kind v1.FailureKind
	switch {
	// The app's token and permissions: every number of the app meets the same answer.
	case code == 0 || code == 190:
		diagnostic, kind = v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION
	case code == 3 || code == 10 || code >= 200 && code <= 299:
		diagnostic, kind = v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION
	// The number, its WhatsApp Business account or its payment: this sender alone.
	case slices.Contains([]int{368, 131005, 131031, 131037, 131042, 131045, 133006, 133010}, code):
		diagnostic, kind = v1.Diagnostic_DIAGNOSTIC_SENDER_REFUSED, v1.FailureKind_FAILURE_KIND_PERMISSION
	case slices.Contains([]int{132001, 132015, 132016, 134100, 134101, 134102}, code):
		diagnostic, kind = v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT
	case slices.Contains([]int{4, 80007, 130429, 131048, 131056, 131057}, code):
		diagnostic, kind = v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED
	case code == 131050:
		diagnostic, kind = v1.Diagnostic_DIAGNOSTIC_MARKETING_STOPPED, v1.FailureKind_FAILURE_KIND_OPTED_OUT
	// Meta withholds the message by its own rules on what a person receives.
	case slices.Contains([]int{130472, 131049, 131066}, code):
		diagnostic, kind = v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED, v1.FailureKind_FAILURE_KIND_THROTTLED
	case slices.Contains([]int{130403, 130497, 131021, 131026}, code):
		diagnostic, kind = v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, v1.FailureKind_FAILURE_KIND_DESTINATION
	case slices.Contains([]int{100, 131008, 131009, 131047, 131051, 131052, 131053, 131055, 132000, 132005, 132007, 132012, 132018}, code):
		diagnostic, kind = v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT
	default:
		return Failure{}, false
	}
	return Failure{diagnostic, kind}, true
}

// failureKind is the kind a delivery failure code carries, ambiguous when Meta's code is unknown.
func failureKind(code int) v1.FailureKind {
	if f, ok := Classify(code); ok {
		return f.Kind
	}
	return v1.FailureKind_FAILURE_KIND_AMBIGUOUS
}
