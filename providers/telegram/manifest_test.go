package telegram_test

import (
	"encoding/json"
	"testing"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/providers/telegram"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManifestTakesOneBotPerAccount(t *testing.T) {
	manifest := telegram.New(nil, "").Manifest
	assert.Equal(t, v1.SendersPerAccount_SENDERS_PER_ACCOUNT_ONE, manifest.GetSendersPerAccount())
	assert.Equal(t, "bot", manifest.GetAccountNoun())
	assert.Equal(t, "bots", manifest.GetAccountNounPlural())
	assert.False(t, manifest.GetBuiltIn())
}

func TestManifestListsItsInboundAdapter(t *testing.T) {
	adapters := telegram.New(nil, "").Manifest.GetInboundAdapters()
	require.Len(t, adapters, 1)
	assert.Equal(t, "telegram", adapters[0].GetName())
	assert.NotEmpty(t, adapters[0].GetSecretSchemaJson())
}

func TestManifestDescribesItsUseAndTheIdentityOfABot(t *testing.T) {
	manifest := telegram.New(nil, "").Manifest
	assert.NotEmpty(t, manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_TELEGRAM_BOT.String()])
	assert.Equal(t, int32(30), manifest.GetSendPerSecond())
	assert.Contains(t, manifest.GetCapabilities(), v1.Capability_CAPABILITY_HOOK_SETUP)
	var account struct {
		Identity   []string `json:"x-identity"`
		Properties map[string]struct {
			Until string `json:"x-identity-until"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal([]byte(manifest.GetAccountSchemaJson()), &account))
	// A bot is identified by its token's id.
	assert.Equal(t, []string{"token"}, account.Identity)
	assert.Equal(t, ":", account.Properties["token"].Until)
}

// The bot's username is what Telegram reports for its token, so its use schema never asks for it.
func TestManifestTakesTheBotUsernameFromTelegram(t *testing.T) {
	raw := telegram.New(nil, "").Manifest.GetUseSchemasJson()[v1.Capability_CAPABILITY_TELEGRAM_BOT.String()]
	var schema struct {
		Identity   []string `json:"x-identity"`
		Properties map[string]struct {
			ReadOnly bool `json:"readOnly"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &schema))
	assert.Equal(t, []string{"username"}, schema.Identity)
	assert.True(t, schema.Properties["username"].ReadOnly)
}
