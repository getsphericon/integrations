package salesforce

import "github.com/getsphericon/integrations"

// WithPageOperations lowers what a page of opportunities holds, so that a test sees a history split between pages.
func WithPageOperations(provider integrations.Provider, operations int) integrations.Provider {
	provider.ImportStreams.(*Adapter).pageOperations = operations
	return provider
}
