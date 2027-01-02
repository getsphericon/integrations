package shopify_test

import (
	"testing"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func metafield(namespace, key, value string) object {
	return object{"namespace": namespace, "key": key, "type": "single_line_text_field", "value": value}
}

func TestShopifyCustomerPage(t *testing.T) {
	each(t, func(t *testing.T, mode string) {
		result := importPage(t, mode, &v1.ReadImportPageRequest{
			Account: shop, StreamId: "customers", SyncMode: "all", Checkpoint: []byte("previous-page"),
		}, func(query string, variables object) any {
			assert.Equal(t, "previous-page", variables["after"])
			assert.NotContains(t, query, "paymentMethods")
			assert.Contains(t, query, "marketingState marketingUpdatedAt")
			return data(object{"customers": pageBefore("next-page", object{
				"id": "gid://shopify/Customer/42", "firstName": "Ada", "lastName": "Lovelace",
				"defaultEmailAddress": object{
					"emailAddress": "ada@example.com", "marketingState": "SUBSCRIBED", "marketingUpdatedAt": "2026-05-01T10:00:00Z",
				},
				"defaultPhoneNumber": object{"phoneNumber": "+12025550144"},
				"metafields": page(
					metafield("custom", "loyalty_tier", "gold"),
					metafield("custom", "api_token", "sensitive"),
					metafield("internal", "cart", "technical"),
				),
			})})
		})
		assert.Nil(t, result.GetIssue())
		assert.False(t, result.GetComplete())
		assert.Equal(t, "next-page", string(result.GetCheckpoint()))
		assert.Equal(t, "fixture", result.GetAccountKey())
		require.Len(t, result.GetOperations(), 1)
		assert.Empty(t, cmp.Diff(&v1.Customer{
			ExternalId: "42", FirstName: "Ada", LastName: "Lovelace", Email: "ada@example.com", Phone: "+12025550144",
			Properties: map[string]*structpb.Value{"custom.loyalty_tier": structpb.NewStringValue("gold")},
			EmailSubscription: &v1.EmailSubscription{
				State:      v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED,
				RecordedAt: timestamppb.New(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)),
			},
		}, result.GetOperations()[0].GetCustomer(), protocmp.Transform()))
	})
}

// readCustomer returns what the import makes of a customer with an email address.
func readCustomer(t *testing.T, mode string, address object) *v1.Customer {
	t.Helper()
	result := importPage(t, mode, &v1.ReadImportPageRequest{Account: shop, StreamId: "customers", SyncMode: "all"},
		func(query string, _ object) any {
			assert.Contains(t, query, "marketingOptInLevel")
			return data(object{"customers": page(object{
				"id": "gid://shopify/Customer/42", "verifiedEmail": true, "defaultEmailAddress": address, "metafields": page(),
			})})
		})
	require.Nil(t, result.GetIssue())
	require.Len(t, result.GetOperations(), 1)
	customer := result.GetOperations()[0].GetCustomer()
	require.Equal(t, "42", customer.GetExternalId())
	return customer
}

func TestShopifyCustomerEmailSubscription(t *testing.T) {
	recorded := timestamppb.New(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	for state, want := range map[string]*v1.EmailSubscription{
		"SUBSCRIBED":     {State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED, RecordedAt: recorded},
		"UNSUBSCRIBED":   {State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED, RecordedAt: recorded},
		"NOT_SUBSCRIBED": nil,
		"PENDING":        nil,
		"INVALID":        nil,
	} {
		t.Run(state, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				customer := readCustomer(t, mode, object{
					"emailAddress": "ada@example.com", "marketingState": state, "marketingUpdatedAt": "2026-05-01T10:00:00Z",
				})
				assert.Empty(t, cmp.Diff(want, customer.GetEmailSubscription(), protocmp.Transform()))
			})
		})
	}
}

func TestShopifyCustomerEmailProven(t *testing.T) {
	const email = "ada@example.com"
	for name, test := range map[string]struct {
		email, state string
		level        any
		proven       bool
	}{
		"confirmed":                  {email, "SUBSCRIBED", "CONFIRMED_OPT_IN", true},
		"single opt-in":              {email, "SUBSCRIBED", "SINGLE_OPT_IN", false},
		"unknown":                    {email, "SUBSCRIBED", "UNKNOWN", false},
		"no level":                   {email, "SUBSCRIBED", nil, false},
		"waiting for the click":      {email, "PENDING", "CONFIRMED_OPT_IN", false},
		"unsubscribed":               {email, "UNSUBSCRIBED", "CONFIRMED_OPT_IN", false},
		"never subscribed":           {email, "NOT_SUBSCRIBED", "CONFIRMED_OPT_IN", false},
		"invalid":                    {email, "INVALID", "CONFIRMED_OPT_IN", false},
		"verifiedEmail alone":        {email, "NOT_SUBSCRIBED", nil, false},
		"confirmed, without address": {"", "SUBSCRIBED", "CONFIRMED_OPT_IN", false},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, func(t *testing.T, mode string) {
				customer := readCustomer(t, mode, object{
					"emailAddress": test.email, "marketingState": test.state, "marketingOptInLevel": test.level,
				})
				assert.Equal(t, test.email, customer.GetEmail())
				assert.Equal(t, test.proven, customer.GetEmailProven())
			})
		})
	}
}
