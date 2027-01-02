package ses_test

import (
	"net/http"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/testing/protocmp"
)

func TestSESCheckUsesOnlyConfiguredAccount(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL_SESV2", "https://ambient.example.com")
	t.Setenv("AWS_ACCESS_KEY_ID", "ambient-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ambient-secret")
	t.Setenv("AWS_SESSION_TOKEN", "ambient-token")
	t.Setenv("AWS_PROFILE", "missing-profile")
	t.Setenv("AWS_USE_FIPS_ENDPOINT", "not-a-bool")

	each(t, answer(http.StatusOK, "", workingAccount), func(t *testing.T, executor integrations.Executor, s *service) {
		report := check(t, executor, &v1.CheckConnectionRequest{Account: accountOf(map[string]string{
			"region": "eu-west-1", "accessKeyId": "fixture", "secretAccessKey": "fixture-secret",
		})})
		assert.Empty(t, cmp.Diff(&v1.CheckConnectionResponse{
			Access:    v1.CheckState_CHECK_STATE_AVAILABLE,
			SendQuota: &v1.SendQuota{PerSecond: proto.Int64(14), PerDay: proto.Int64(50000)},
			Features: []*v1.FeatureCheck{{
				Capability: v1.Capability_CAPABILITY_EMAIL_SEND, Availability: v1.CheckState_CHECK_STATE_AVAILABLE,
			}},
		}, report, protocmp.Transform()))
		calls := s.calls()
		require.Len(t, calls, 1)
		assert.Equal(t, "GET email.eu-west-1.amazonaws.com/v2/email/account", calls[0].name)
		authorization := calls[0].header.Get("Authorization")
		assert.Contains(t, authorization, "Credential=fixture/")
		assert.Contains(t, authorization, "/eu-west-1/ses/")
		assert.NotContains(t, calls[0].header, "X-Amz-Security-Token")
	})
}
