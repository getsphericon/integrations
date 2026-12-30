package integrations

import (
	"context"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// CallbackExecutor verifies and normalizes a public callback without storing
// facts or answering the HTTP request.
type CallbackExecutor interface {
	VerifyCallback(context.Context, *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error)
}

// MaxEventSourceOperations bounds the number of items in a single delivery.
const MaxEventSourceOperations = 100

// EventSourceNormalizer normalizes an authenticated body without access to
// the caller's Key, Workspace, source state or trust declaration.
type EventSourceNormalizer interface {
	NormalizeEventSource(context.Context, *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error)
}

// ImportStreamReader reads an account-bound page without modifying provider state.
type ImportStreamReader interface {
	ReadImportPage(context.Context, *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error)
}

// TopicSubscriber reconciles a declared topic at the exact receiving address.
type TopicSubscriber interface {
	SetTopicSubscription(context.Context, *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error)
}

// The bounds of the forms of an account. An adapter leaves out what is past them.
const (
	MaxConsentForms     = 500
	MaxConsentQuestions = 100
	MaxConsentID        = 256
)

// ConsentFormLister reads the forms of an account whose questions can record a person's consent.
type ConsentFormLister interface {
	ListConsentForms(context.Context, *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error)
}

// NotificationResolver reads the verified reference with the Connection account access.
type NotificationResolver interface {
	ResolveNotification(context.Context, *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error)
}

// MaxNotificationReferences bounds the occurrences one delivery can name.
const MaxNotificationReferences = 1000

// MaxNotificationFactsBytes bounds what a reference keeps of its callback.
const MaxNotificationFactsBytes = 16 << 10

// ValidNotificationReference checks the bounded reference before storing or resolving it.
func ValidNotificationReference(ref *v1.NotificationReference) bool {
	return ref.GetKind() != "" && len(ref.GetKind()) <= 128 &&
		ref.GetId() != "" && len(ref.GetId()) <= 512 && len(ref.GetFacts()) <= MaxNotificationFactsBytes &&
		strings.TrimSpace(ref.GetDeliveryId()) != "" && len(ref.GetDeliveryId()) <= 512
}
