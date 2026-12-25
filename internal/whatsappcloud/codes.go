package whatsappcloud

import v1 "github.com/getsphericon/integrations/gen/integration/v1"

// Failure is what a Meta error code says of a send or a delivery.
type Failure struct {
	Diagnostic v1.Diagnostic
	Kind       v1.FailureKind
}

// Classify maps a Meta error code to its diagnostic and failure kind.
func Classify(code int) (Failure, bool) {
	switch code {
	case 190, 0:
		return Failure{v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION}, true
	case 10, 200, 131005, 131031, 368:
		return Failure{v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION}, true
	case 130429, 131056:
		return Failure{v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED}, true
	case 131049:
		return Failure{v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED, v1.FailureKind_FAILURE_KIND_THROTTLED}, true
	case 131050:
		return Failure{v1.Diagnostic_DIAGNOSTIC_MARKETING_STOPPED, v1.FailureKind_FAILURE_KIND_OPTED_OUT}, true
	case 131026:
		return Failure{v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, v1.FailureKind_FAILURE_KIND_DESTINATION}, true
	case 130403:
		return Failure{v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_DESTINATION}, true
	case 132001, 132015, 132016, 134102:
		return Failure{v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT}, true
	case 132000, 132018, 131047, 131055, 134100, 100:
		return Failure{v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT}, true
	default:
		return Failure{}, false
	}
}

// failureKind is the kind a delivery failure code carries, ambiguous when Meta's code is unknown.
func failureKind(code int) v1.FailureKind {
	if f, ok := Classify(code); ok {
		return f.Kind
	}
	return v1.FailureKind_FAILURE_KIND_AMBIGUOUS
}
