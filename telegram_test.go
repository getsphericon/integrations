package integrations_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/telegram"
)

func TestTelegramIdentifiesBot(t *testing.T) {
	const token = "123:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bot"+token+"/getMe" {
			t.Errorf("unexpected Bot API path")
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":123,"is_bot":true,"username":"fixture_bot"}}`))
	}))
	defer fixture.Close()
	registry := integrations.NewRegistry()
	if err := registry.Register(telegram.New(fixture.Client(), fixture.URL)); err != nil {
		t.Fatal(err)
	}
	out, err := registry.Telegram(context.Background(), &v1.TelegramRequest{
		Token: token, Operation: &v1.TelegramRequest_Identify{Identify: &v1.TelegramIdentify{}},
	})
	if err != nil || out.GetBotId() != 123 || out.GetUsername() != "fixture_bot" {
		t.Fatalf("identify returned %v, %v", out, err)
	}
}
