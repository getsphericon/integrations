package telegram_test

import (
	"encoding/json"
	"testing"

	"google.golang.org/protobuf/proto"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/telegram"
)

func TestManifestTakesOneBotPerAccount(t *testing.T) {
	manifest := telegram.New(nil, "").Manifest()
	if manifest.GetSendersPerAccount() != v1.SendersPerAccount_SENDERS_PER_ACCOUNT_ONE ||
		manifest.GetAccountNoun() != "bot" || manifest.GetAccountNounPlural() != "bots" || manifest.GetBuiltIn() {
		t.Fatalf("unexpected manifest: %v", manifest)
	}
}

func TestManifestInboundAdaptersSurviveTheWire(t *testing.T) {
	in := &v1.ProviderManifest{
		ProviderId:        "x",
		SendersPerAccount: v1.SendersPerAccount_SENDERS_PER_ACCOUNT_MANY,
		BuiltIn:           true,
		InboundAdapters:   []*v1.InboundAdapter{{Name: "hook", SigningScheme: "hmac-sha256", SecretSchemaJson: `{"type":"object"}`}},
	}
	raw, err := proto.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out := &v1.ProviderManifest{}
	if err := proto.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(in, out) {
		t.Fatalf("round trip differs: %v", out)
	}
}

func TestManifestListsItsInboundAdapter(t *testing.T) {
	adapters := telegram.New(nil, "").Manifest().GetInboundAdapters()
	if len(adapters) != 1 || adapters[0].GetName() != "telegram" || adapters[0].GetSecretSchemaJson() == "" {
		t.Fatalf("unexpected inbound adapters: %v", adapters)
	}
}

func TestManifestDescribesItsUseAndTheIdentityOfABot(t *testing.T) {
	manifest := telegram.New(nil, "").Manifest()
	if manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_TELEGRAM_BOT.String()] == "" || manifest.GetSendPerSecond() != 30 {
		t.Fatalf("want a use schema and the bot's send rate: %v", manifest)
	}
	var account struct {
		Identity   []string `json:"x-identity"`
		Properties map[string]struct {
			Until string `json:"x-identity-until"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(manifest.GetAccountSchemaJson()), &account); err != nil {
		t.Fatal(err)
	}
	if len(account.Identity) != 1 || account.Identity[0] != "token" || account.Properties["token"].Until != ":" {
		t.Fatalf("want a bot identified by its token's id: %+v", account)
	}
	hasHook := false
	for _, capability := range manifest.GetCapabilities() {
		hasHook = hasHook || capability == v1.Capability_CAPABILITY_HOOK_SETUP
	}
	if !hasHook {
		t.Fatal("want the hook setup capability")
	}
}

// The bot's username is what Telegram reports for its token, so its use schema never asks for it.
func TestManifestTakesTheBotUsernameFromTelegram(t *testing.T) {
	raw := telegram.New(nil, "").Manifest().GetUseSchemasJson()[v1.Capability_CAPABILITY_TELEGRAM_BOT.String()]
	var schema struct {
		Identity   []string `json:"x-identity"`
		Properties map[string]struct {
			ReadOnly bool `json:"readOnly"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.Identity) != 1 || !schema.Properties[schema.Identity[0]].ReadOnly {
		t.Fatalf("the identity of a bot is typed: %s", raw)
	}
}
