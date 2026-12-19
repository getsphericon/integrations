package telegram_test

import (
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
