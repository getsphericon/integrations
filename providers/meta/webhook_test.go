package meta_test

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	exampleNumber  = "106540352242922"
	secondNumber   = "106540352249999"
	exampleUser    = "US.13491208655302741918"
	exampleParent  = "US.ENT.506847293015824"
	previousUser   = "US.10230984751029384756"
	previousParent = "US.ENT.918273645500112"
	exampleWamid   = "wamid.HBgLMTY1MDM4Nzk0MzkVAgASGBQzQUFERjg0NDEzNDdFODU3MUMxMAA="
	systemWamid    = "wamid.HBgLMTk4MzU1NTE5NzQVAgASGAoxMTgyMDg2MjY3AA=="
)

// example is one of Meta's documented webhooks, kept as published in testdata/webhooks.
func example(t *testing.T, name string) string {
	t.Helper()
	body, err := os.ReadFile("testdata/webhooks/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// together is one webhook holding the changes of all of bodies, as Meta batches them.
func together(t *testing.T, bodies ...string) string {
	t.Helper()
	var entries []json.RawMessage
	for _, body := range bodies {
		var payload struct {
			Entry []json.RawMessage `json:"entry"`
		}
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, payload.Entry...)
	}
	body, err := json.Marshal(map[string]any{"object": "whatsapp_business_account", "entry": entries})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func wantEvents(t *testing.T, executor integrations.Executor, body string, want *v1.WhatsAppEvents) {
	t.Helper()
	if got := webhook(t, executor, body).GetWhatsapp(); !proto.Equal(got, want) {
		t.Errorf("want %v\ngot  %v", want, got)
	}
}

func at(seconds int64) *timestamppb.Timestamp { return &timestamppb.Timestamp{Seconds: seconds} }

func TestNamesTheBusinessNumberOfEveryChange(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		other := strings.ReplaceAll(example(t, "message_text"), exampleNumber, secondNumber)
		events := webhook(t, executor, together(t, example(t, "status_failed"), other, example(t, "user_preferences"))).GetWhatsapp()
		if len(events.GetNotices()) != 1 || len(events.GetUpdates()) != 2 {
			t.Fatalf("want a notice and two updates, got %v", events)
		}
		got := []string{
			events.GetNotices()[0].GetWhatsapp().GetBusinessPhoneNumberId(),
			events.GetUpdates()[0].GetBusinessPhoneNumberId(),
			events.GetUpdates()[1].GetBusinessPhoneNumberId(),
		}
		if want := []string{exampleNumber, secondNumber, exampleNumber}; strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("want numbers %v, got %v", want, got)
		}
	})
}

func TestStatusesCarryTheUserIDs(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		// The parent id is not in Meta's example of this status.
		delivered := strings.Replace(example(t, "status_delivered_user_id"), `"recipient_user_id"`,
			`"recipient_parent_user_id": "`+exampleParent+`", "recipient_user_id"`, 1)
		wantEvents(t, executor, delivered, &v1.WhatsAppEvents{Notices: []*v1.DeliveryNotice{{
			EventId: exampleWamid + ":delivered", MessageId: exampleWamid, Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
			Whatsapp: &v1.WhatsAppDeliveryDetails{BusinessPhoneNumberId: exampleNumber, UserId: exampleUser, ParentUserId: exampleParent},
		}}})
		failed := "wamid.HBgLMTY1MDM4Nzk0MzkVAgARGBI0QUQ2MjA4NEYyRkExNjMyREUA"
		wantEvents(t, executor, example(t, "status_failed"), &v1.WhatsAppEvents{Notices: []*v1.DeliveryNotice{{
			EventId: failed + ":failed", MessageId: failed, Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED,
			Destination: "+16505551234", FailureKind: v1.FailureKind_FAILURE_KIND_THROTTLED, Code: "131049",
			Whatsapp: &v1.WhatsAppDeliveryDetails{BusinessPhoneNumberId: exampleNumber, Diagnostic: v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED},
		}}})
		unknown := strings.Replace(example(t, "status_failed"), "131049", "777", 1)
		notices := webhook(t, executor, unknown).GetWhatsapp().GetNotices()
		if len(notices) != 1 || notices[0].GetCode() != "777" || notices[0].GetWhatsapp().GetDiagnostic() != v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED {
			t.Errorf("want no diagnostic for an unknown code, got %v", notices)
		}
	})
}

func TestMessagesCarryTheUserIDs(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		// The parent id is not in Meta's example of this message.
		press := strings.Replace(example(t, "message_button"), `"from_user_id"`,
			`"from_parent_user_id": "`+exampleParent+`", "from_user_id"`, 1)
		wantEvents(t, executor, press, &v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{{
			EventId: exampleWamid, Phone: "+16505551234", UserId: exampleUser, ParentUserId: exampleParent,
			BusinessPhoneNumberId: exampleNumber, OccurredAt: at(1750091045),
			Kind: &v1.WhatsAppUpdate_Button{Button: &v1.WhatsAppButtonReply{
				Payload: "Unsubscribe", Text: "Unsubscribe",
				MessageId: "wamid.HBgLMTQxMjU1NTA4MjkVAgASGBQzQUNCNjk5RDUwNUZGMUZEM0VBRAA=",
			}},
		}}})
	})
}

func TestReportsChangesOfIdentifiers(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		update := func(phone string) *v1.WhatsAppUpdate {
			return &v1.WhatsAppUpdate{
				EventId: systemWamid, Phone: phone, UserId: exampleUser, ParentUserId: exampleParent,
				BusinessPhoneNumberId: exampleNumber, OccurredAt: at(1750269342),
			}
		}
		change := func(newPhone string) *v1.WhatsAppIdentityChange {
			return &v1.WhatsAppIdentityChange{PreviousUserId: previousUser, PreviousParentUserId: previousParent, NewPhone: newPhone}
		}
		number := update("+16505551234")
		number.Kind = &v1.WhatsAppUpdate_NumberChanged{NumberChanged: change("+12195555358")}
		wantEvents(t, executor, example(t, "system_user_changed_number"), &v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{number}})

		withheld := update("+16505551234")
		withheld.Kind = &v1.WhatsAppUpdate_NumberChanged{NumberChanged: change("")}
		body := strings.Replace(example(t, "system_user_changed_number"), `"wa_id": "12195555358",`, "", 1)
		wantEvents(t, executor, body, &v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{withheld}})

		id := update("")
		id.Kind = &v1.WhatsAppUpdate_UserIdChanged{UserIdChanged: change("")}
		wantEvents(t, executor, example(t, "system_user_changed_user_id"), &v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{id}})
	})
}

func TestPreferencesCarryTheUserIDs(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		wantEvents(t, executor, example(t, "user_preferences"), &v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{{
			EventId: "marketing:" + exampleUser + ":resume:1731705721", Phone: "+16505551234", UserId: exampleUser,
			ParentUserId: exampleParent, BusinessPhoneNumberId: exampleNumber, OccurredAt: at(1731705721),
			Kind: &v1.WhatsAppUpdate_Marketing{Marketing: v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_RESUME},
		}}})
	})
}

// An entry that cannot be used is skipped, so that it does not take the others with it.
func TestSkipsWhatItCannotUse(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		events := webhook(t, executor, together(t,
			change("messages", `{"statuses":[{"status":"delivered"}],"messages":[
				{"type":"text","text":{"body":"no id"}},
				{"id":"w1","type":"text"},
				{"id":"w2","type":"button"},
				{"id":"w3","type":"system"},
				{"id":"w4","type":"system","system":{"type":"mystery"}}]}`),
			change("user_preferences", `{"user_preferences":[{"category":"marketing_messages","value":"stop"}]}`),
			example(t, "message_text"))).GetWhatsapp()
		if len(events.GetNotices()) != 0 || len(events.GetUpdates()) != 1 || events.GetUpdates()[0].GetText() != "Does it come in another color?" {
			t.Errorf("want the one usable message, got %v", events)
		}
	})
}

// Meta sends a refused webhook again for days, so what can be read is taken and the loss is told.
func TestTakesWhatItCanReadOfAWebhook(t *testing.T) {
	each(t, http.NotFoundHandler(), func(t *testing.T, executor integrations.Executor) {
		bad := change("messages", `{"statuses":[{"id":"w1","status":"delivered","timestamp":"soon"}],"messages":[7]}`)
		response := webhook(t, executor, together(t, bad, change("messages", `"not an object"`), example(t, "message_text")))
		updates := response.GetWhatsapp().GetUpdates()
		if !response.GetIncomplete() || len(updates) != 1 || updates[0].GetText() != "Does it come in another color?" ||
			len(response.GetWhatsapp().GetNotices()) != 0 {
			t.Errorf("want the readable message of an incomplete webhook, got %v", response)
		}
		if response := webhook(t, executor, example(t, "message_text")); response.GetIncomplete() {
			t.Errorf("want a complete webhook, got %v", response)
		}
		response = webhook(t, executor, `{"object":"whatsapp_business_account"}`)
		if response.GetIncomplete() || response.GetResult() != nil {
			t.Errorf("want an empty webhook, got %v", response)
		}
	})
}
