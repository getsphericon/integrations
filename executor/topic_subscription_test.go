package executor_test

import (
	"errors"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func TestTheCallerMakesTheSecretOfAnAddress(t *testing.T) {
	manifest := directManifest()
	manifest.DataSource.ReceiveEvents.AddressSecretSetting = "webhookToken"
	provider := everyOperation{calls: &calls{}}.direct()
	provider.Manifest = manifest
	for name, executor := range operationExecutors(t, provider) {
		for secret, want := range map[string]error{
			"": integrations.ErrInvalidRequest, "short": integrations.ErrInvalidRequest,
			"with&other=signs-in-an-address": integrations.ErrInvalidRequest, "ABCDEFGHIJKLMNOPQRSTUVWX23": nil,
		} {
			req := &v1.TopicSubscriptionRequest{
				Account: &v1.Account{ProviderId: "direct", SettingsVersion: 2, Id: "store", Access: integrations.ByCredentials(nil)}, TopicId: "orders", Active: true,
				Url: "https://example.com/receive", VerificationSettings: map[string]string{"webhookToken": secret},
			}
			if _, err := executor.SetTopicSubscription(t.Context(), req); !errors.Is(err, want) {
				t.Errorf("%s: %q: want %v, got %v", name, secret, want, err)
			}
			// A subscription is removed by its address alone.
			req.Active = false
			if _, err := executor.SetTopicSubscription(t.Context(), req); err != nil {
				t.Errorf("%s: %q: removing: %v", name, secret, err)
			}
		}
	}
}

func TestRegistrationRefusesASecretOfAnAddressNobodyWouldMake(t *testing.T) {
	for name, change := range map[string]func(*v1.DataSourceDefinition){
		"without topics": func(source *v1.DataSourceDefinition) { source.SubscriptionTopics = nil },
		"asked of the Member": func(source *v1.DataSourceDefinition) {
			source.ReceiveEvents.SettingsSchemaJson = `{"type":"object","properties":{"webhookToken":{"type":"string"}}}`
		},
	} {
		manifest := directManifest()
		manifest.DataSource.ReceiveEvents.AddressSecretSetting = "webhookToken"
		change(manifest.GetDataSource())
		provider := everyOperation{calls: &calls{}}.direct()
		provider.Manifest = manifest
		if len(manifest.GetDataSource().GetSubscriptionTopics()) == 0 {
			provider.Topics = nil
		}
		if err := executor.NewRegistry().Register(provider); err == nil {
			t.Errorf("%s: registered", name)
		}
	}
}
