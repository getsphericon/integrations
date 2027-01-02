package ses_test

import (
	"encoding/json"
	"regexp"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/ses"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/testing/protocmp"
)

func TestManifestListsItsInboundAdapters(t *testing.T) {
	var names []string
	for _, adapter := range ses.New(nil).Manifest.GetInboundAdapters() {
		assert.NotEmpty(t, adapter.GetSigningScheme(), adapter.GetName())
		assert.NotEmpty(t, adapter.GetSecretSchemaJson(), adapter.GetName())
		names = append(names, adapter.GetName())
	}
	assert.Equal(t, []string{"sns", "eventPublishing"}, names)
}

func TestManifestShowsASenderByItsFromAddressAndName(t *testing.T) {
	raw := ses.New(nil).Manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_EMAIL_SEND.String()]
	var schema struct {
		Required   []string                   `json:"required"`
		Identity   []string                   `json:"x-identity"`
		Name       string                     `json:"x-sender-name"`
		Checked    []string                   `json:"x-checked"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &schema))
	assert.Equal(t, []string{"from"}, schema.Identity)
	assert.Equal(t, []string{"from"}, schema.Required)
	assert.Equal(t, "fromName", schema.Name)
	// The settings that the check of the account reads.
	assert.Equal(t, []string{"configurationSet"}, schema.Checked)
	assert.Contains(t, schema.Properties, "configurationSet")
}

// SES keeps the envelope of a Sending domain.
func TestManifestReadsMailFrom(t *testing.T) {
	assert.True(t, ses.New(nil).Manifest.GetReadsMailFrom())
}

func TestManifestNamesTheSendQuotaPermission(t *testing.T) {
	assert.Equal(t, "ses:GetAccount", ses.New(nil).Manifest.GetSendQuotaPermission())
}

func TestManifestNamesTheMailFromPermissionAndEchoesOrigin(t *testing.T) {
	manifest := ses.New(nil).Manifest
	assert.Equal(t, "ses:GetEmailIdentity", manifest.GetMailFromPermission())
	origin := []*v1.EchoHeader{{Name: "X-SES-MESSAGE-TAGS", Value: "sphericon-origin={origin}"}}
	require.Len(t, manifest.GetInboundAdapters(), 2)
	for _, adapter := range manifest.GetInboundAdapters() {
		assert.Empty(t, cmp.Diff(origin, adapter.GetOriginHeaders(), protocmp.Transform()), adapter.GetName())
	}
}

// The account schema holds the endpoint to what ValidEndpoint accepts, so the app checks it from the
// manifest and names no Provider.
func TestAccountSchemaPatternMatchesValidEndpoint(t *testing.T) {
	var schema struct {
		Properties map[string]struct {
			Pattern string `json:"pattern"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal([]byte(ses.New(nil).Manifest.GetAccountSchemaJson()), &schema))
	pattern, err := regexp.Compile(schema.Properties["endpoint"].Pattern)
	require.NoError(t, err)
	for endpoint, valid := range map[string]bool{
		"https://email.example.com":      true,
		"https://email.example.com/v2":   true,
		"https://email.example.com:8443": true,
		"http://email.example.com":       false,
		"https://":                       false,
		"https://user@email.example.com": false,
		"https://email.example.com?x=1":  false,
		"https://email.example.com#frag": false,
		"ftp://email.example.com":        false,
		"https://email example.com":      false,
	} {
		t.Run(endpoint, func(t *testing.T) {
			assert.Equal(t, valid, pattern.MatchString(endpoint), "the schema")
			assert.Equal(t, valid, ses.ValidEndpoint(endpoint), "ValidEndpoint")
		})
	}
}
