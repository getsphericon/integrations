package ses_test

import (
	"encoding/json"
	"regexp"
	"slices"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/ses"
)

func TestManifestListsItsInboundAdapters(t *testing.T) {
	var names []string
	for _, adapter := range ses.New(nil).Manifest().GetInboundAdapters() {
		if adapter.GetSigningScheme() == "" || adapter.GetSecretSchemaJson() == "" {
			t.Fatalf("incomplete inbound adapter: %v", adapter)
		}
		names = append(names, adapter.GetName())
	}
	if len(names) != 2 || names[0] != "sns" || names[1] != "eventPublishing" {
		t.Fatalf("unexpected inbound adapters: %v", names)
	}
}

func TestManifestShowsASenderByItsFromAddressAndName(t *testing.T) {
	raw := ses.New(nil).Manifest().GetUseSchemasJson()[v1.Capability_CAPABILITY_EMAIL_SEND.String()]
	var schema struct {
		Required   []string                   `json:"required"`
		Identity   []string                   `json:"x-identity"`
		Name       string                     `json:"x-sender-name"`
		Checked    []string                   `json:"x-checked"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(schema.Identity, []string{"from"}) || !slices.Equal(schema.Required, []string{"from"}) || schema.Name != "fromName" {
		t.Fatalf("the email use schema is %s", raw)
	}
	if !slices.Equal(schema.Checked, []string{"configurationSet"}) {
		t.Fatalf("the email use schema names no setting the account check reads: %s", raw)
	}
	if _, ok := schema.Properties["configurationSet"]; !ok {
		t.Fatalf("the email use schema has no configuration set: %s", raw)
	}
}

func TestManifestReadsMailFrom(t *testing.T) {
	if !ses.New(nil).Manifest().GetReadsMailFrom() {
		t.Fatal("SES keeps the envelope of a Sending domain, and its manifest says so")
	}
}

func TestManifestNamesTheSendQuotaPermission(t *testing.T) {
	if permission := ses.New(nil).Manifest().GetSendQuotaPermission(); permission != "ses:GetAccount" {
		t.Fatalf("the permission to read the send quota is %q", permission)
	}
}

func TestManifestNamesTheMailFromPermissionAndEchoesOrigin(t *testing.T) {
	manifest := ses.New(nil).Manifest()
	if manifest.GetMailFromPermission() != "ses:GetEmailIdentity" {
		t.Fatalf("the permission to read MAIL FROM is %q", manifest.GetMailFromPermission())
	}
	for _, adapter := range manifest.GetInboundAdapters() {
		headers := adapter.GetOriginHeaders()
		if len(headers) != 1 || headers[0].GetName() != "X-SES-MESSAGE-TAGS" || headers[0].GetValue() != "sphericon-origin={origin}" {
			t.Fatalf("adapter %s echoes origin as %v", adapter.GetName(), headers)
		}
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
	if err := json.Unmarshal([]byte(ses.New(nil).Manifest().GetAccountSchemaJson()), &schema); err != nil {
		t.Fatal(err)
	}
	pattern := regexp.MustCompile(schema.Properties["endpoint"].Pattern)
	for _, endpoint := range []string{
		"https://email.example.com", "https://email.example.com/v2", "https://email.example.com:8443",
		"http://email.example.com", "https://", "https://user@email.example.com", "https://email.example.com?x=1",
		"https://email.example.com#frag", "ftp://email.example.com", "https://email example.com",
	} {
		if got, want := pattern.MatchString(endpoint), ses.ValidEndpoint(endpoint); got != want {
			t.Errorf("endpoint %q: the schema says %v, ValidEndpoint %v", endpoint, got, want)
		}
	}
}
