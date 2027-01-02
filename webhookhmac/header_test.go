package webhookhmac_test

import (
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/webhookhmac"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
)

func sent(name string, values ...string) *v1.CallbackHeader {
	return &v1.CallbackHeader{Name: name, Values: lo.Map(values, func(value string, _ int) []byte { return []byte(value) })}
}

func TestHeader(t *testing.T) {
	for name, test := range map[string]struct {
		headers []*v1.CallbackHeader
		want    string
	}{
		"one value":        {[]*v1.CallbackHeader{sent("X-Topic", "orders"), sent("X-Other", "other")}, "orders"},
		"in another case":  {[]*v1.CallbackHeader{sent("x-tOPIC", "orders")}, "orders"},
		"absent":           {[]*v1.CallbackHeader{sent("X-Other", "other")}, ""},
		"without a value":  {[]*v1.CallbackHeader{sent("X-Topic")}, ""},
		"of two values":    {[]*v1.CallbackHeader{sent("X-Topic", "orders", "orders")}, ""},
		"sent twice":       {[]*v1.CallbackHeader{sent("X-Topic", "orders"), sent("x-topic", "customers")}, ""},
		"twice, one empty": {[]*v1.CallbackHeader{sent("X-Topic", ""), sent("x-topic", "orders")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, webhookhmac.Header(&v1.VerifyCallbackRequest{Headers: test.headers}, "X-Topic"))
		})
	}
}

func TestBasicAuth(t *testing.T) {
	const aliceOpen = "Basic YWxpY2U6b3Blbg=="
	for name, test := range map[string]struct {
		headers        []*v1.CallbackHeader
		user, password string
		ok             bool
	}{
		"given":      {[]*v1.CallbackHeader{sent("authorization", aliceOpen)}, "alice", "open", true},
		"absent":     {nil, "", "", false},
		"of a token": {[]*v1.CallbackHeader{sent("Authorization", "Bearer YWxpY2U6b3Blbg==")}, "", "", false},
		"sent twice": {[]*v1.CallbackHeader{sent("Authorization", aliceOpen), sent("Authorization", aliceOpen)}, "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			user, password, ok := webhookhmac.BasicAuth(&v1.VerifyCallbackRequest{Headers: test.headers})
			assert.Equal(t, test.ok, ok)
			assert.Equal(t, test.user, user)
			assert.Equal(t, test.password, password)
		})
	}
}
