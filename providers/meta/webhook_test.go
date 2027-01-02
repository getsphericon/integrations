package meta_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/jsontest"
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
	failedWamid    = "wamid.HBgLMTY1MDM4Nzk0MzkVAgARGBI0QUQ2MjA4NEYyRkExNjMyREUA"
	textWamid      = "wamid.HBgLMTY1MDM4Nzk0MzkVAgASGBQzQTRBNjU5OUFFRTAzODEwMTQ0RgA="
)

// exampleValue is the path of what the one change of an example says.
const exampleValue = "/entry/0/changes/0/value"

// example is one of Meta's documented webhooks, kept as published in testdata/webhooks, after changes.
func example(t *testing.T, name string, changes ...jsontest.Change) string {
	t.Helper()
	body, err := os.ReadFile("testdata/webhooks/" + name + ".json")
	require.NoError(t, err)
	if len(changes) == 0 {
		return string(body)
	}
	return jsontest.Edit(t, string(body), changes...)
}

// together is one webhook holding the changes of all of bodies, as Meta batches them.
func together(t *testing.T, bodies ...string) string {
	t.Helper()
	entries := []json.RawMessage{}
	for _, body := range bodies {
		var payload struct {
			Entry []json.RawMessage `json:"entry"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &payload))
		entries = append(entries, payload.Entry...)
	}
	return jsontest.Of(object{"object": "whatsapp_business_account", "entry": entries})
}

func at(seconds int64) *timestamppb.Timestamp { return &timestamppb.Timestamp{Seconds: seconds} }

// textUpdate is the message of the example message_text to this number of the business.
func textUpdate(number string) *v1.WhatsAppUpdate {
	return &v1.WhatsAppUpdate{
		EventId: textWamid, Phone: "+16505551234", UserId: exampleUser, BusinessPhoneNumberId: number, OccurredAt: at(1749416383),
		Kind: &v1.WhatsAppUpdate_Text{Text: "Does it come in another color?"},
	}
}

// resumed is the change of the example user_preferences.
func resumed() *v1.WhatsAppUpdate {
	return &v1.WhatsAppUpdate{
		EventId: "marketing:" + exampleUser + ":resume:1731705721", Phone: "+16505551234", UserId: exampleUser,
		ParentUserId: exampleParent, BusinessPhoneNumberId: exampleNumber, OccurredAt: at(1731705721),
		Kind: &v1.WhatsAppUpdate_Marketing{Marketing: v1.WhatsAppMarketingPreference_WHATS_APP_MARKETING_PREFERENCE_RESUME},
	}
}

// undelivered is the notice of the example status_failed with these particulars.
func undelivered(code string, kind v1.FailureKind, diagnostic v1.Diagnostic) *v1.DeliveryNotice {
	return &v1.DeliveryNotice{
		EventId: failedWamid + ":failed", MessageId: failedWamid, Status: v1.DeliveryStatus_DELIVERY_STATUS_UNDELIVERED,
		Destination: "+16505551234", FailureKind: kind, Code: code,
		Whatsapp: &v1.WhatsAppDeliveryDetails{BusinessPhoneNumberId: exampleNumber, Diagnostic: diagnostic},
	}
}

func TestNamesTheBusinessNumberOfEveryChange(t *testing.T) {
	other := example(t, "message_text", jsontest.Replace(exampleValue+"/metadata/phone_number_id", secondNumber))
	body := together(t, example(t, "status_failed"), other, example(t, "user_preferences"))
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
		same(t, verified(&v1.WhatsAppEvents{
			Notices: []*v1.DeliveryNotice{undelivered("131049", v1.FailureKind_FAILURE_KIND_THROTTLED, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED)},
			Updates: []*v1.WhatsAppUpdate{textUpdate(secondNumber), resumed()},
		}), webhook(t, executor, body))
	})
}

func TestStatusesCarryTheUserIDs(t *testing.T) {
	for name, test := range map[string]struct {
		body string
		want *v1.DeliveryNotice
	}{
		// The parent id is not in Meta's example of this status.
		"delivered": {
			example(t, "status_delivered_user_id", jsontest.Add(exampleValue+"/statuses/0/recipient_parent_user_id", exampleParent)),
			&v1.DeliveryNotice{
				EventId: exampleWamid + ":delivered", MessageId: exampleWamid, Status: v1.DeliveryStatus_DELIVERY_STATUS_DELIVERED,
				Whatsapp: &v1.WhatsAppDeliveryDetails{BusinessPhoneNumberId: exampleNumber, UserId: exampleUser, ParentUserId: exampleParent},
			},
		},
		"failed": {
			example(t, "status_failed"),
			undelivered("131049", v1.FailureKind_FAILURE_KIND_THROTTLED, v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED),
		},
		"failed with an unknown code": {
			example(t, "status_failed", jsontest.Replace(exampleValue+"/statuses/0/errors/0/code", 777)),
			undelivered("777", v1.FailureKind_FAILURE_KIND_AMBIGUOUS, v1.Diagnostic_DIAGNOSTIC_UNSPECIFIED),
		},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
				same(t, verified(&v1.WhatsAppEvents{Notices: []*v1.DeliveryNotice{test.want}}), webhook(t, executor, test.body))
			})
		})
	}
}

func TestMessagesCarryTheUserIDs(t *testing.T) {
	// The parent id is not in Meta's example of this message.
	press := example(t, "message_button", jsontest.Add(exampleValue+"/messages/0/from_parent_user_id", exampleParent))
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
		same(t, verified(&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{{
			EventId: exampleWamid, Phone: "+16505551234", UserId: exampleUser, ParentUserId: exampleParent,
			BusinessPhoneNumberId: exampleNumber, OccurredAt: at(1750091045),
			Kind: &v1.WhatsAppUpdate_Button{Button: &v1.WhatsAppButtonReply{
				Payload: "Unsubscribe", Text: "Unsubscribe",
				MessageId: "wamid.HBgLMTQxMjU1NTA4MjkVAgASGBQzQUNCNjk5RDUwNUZGMUZEM0VBRAA=",
			}},
		}}}), webhook(t, executor, press))
	})
}

func TestReportsChangesOfIdentifiers(t *testing.T) {
	change := func(newPhone string) *v1.WhatsAppIdentityChange {
		return &v1.WhatsAppIdentityChange{PreviousUserId: previousUser, PreviousParentUserId: previousParent, NewPhone: newPhone}
	}
	update := func(phone string) *v1.WhatsAppUpdate {
		return &v1.WhatsAppUpdate{
			EventId: systemWamid, Phone: phone, UserId: exampleUser, ParentUserId: exampleParent,
			BusinessPhoneNumberId: exampleNumber, OccurredAt: at(1750269342),
		}
	}
	number, withheld, id := update("+16505551234"), update("+16505551234"), update("")
	number.Kind = &v1.WhatsAppUpdate_NumberChanged{NumberChanged: change("+12195555358")}
	withheld.Kind = &v1.WhatsAppUpdate_NumberChanged{NumberChanged: change("")}
	id.Kind = &v1.WhatsAppUpdate_UserIdChanged{UserIdChanged: change("")}
	for name, test := range map[string]struct {
		body string
		want *v1.WhatsAppUpdate
	}{
		"a new number":          {example(t, "system_user_changed_number"), number},
		"a new number withheld": {example(t, "system_user_changed_number", jsontest.Remove(exampleValue+"/messages/0/system/wa_id")), withheld},
		"a new user id":         {example(t, "system_user_changed_user_id"), id},
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
				same(t, verified(&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{test.want}}), webhook(t, executor, test.body))
			})
		})
	}
}

func TestPreferencesCarryTheUserIDs(t *testing.T) {
	each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
		same(t, verified(&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{resumed()}}), webhook(t, executor, example(t, "user_preferences")))
	})
}

// An entry that cannot be used is skipped, so that it does not take the others with it.
func TestSkipsWhatItCannotUse(t *testing.T) {
	message := func(message object) string { return change("messages", object{"messages": list{message}}) }
	for name, unusable := range map[string]string{
		"a status without an id":       change("messages", object{"statuses": list{object{"status": "delivered"}}}),
		"a text without an id":         message(object{"type": "text", "text": object{"body": "no id"}}),
		"a text without its text":      message(object{"id": "w1", "type": "text"}),
		"a button without its press":   message(object{"id": "w2", "type": "button"}),
		"a system message without one": message(object{"id": "w3", "type": "system"}),
		"an unknown system message":    message(object{"id": "w4", "type": "system", "system": object{"type": "mystery"}}),
		"a preference of no one": change("user_preferences", object{"user_preferences": list{
			object{"category": "marketing_messages", "value": "stop"},
		}}),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
				same(t, verified(&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{textUpdate(exampleNumber)}}),
					webhook(t, executor, together(t, unusable, example(t, "message_text"))))
			})
		})
	}
}

// Meta sends a refused webhook again for days, so what can be read is taken and the loss is told.
func TestTakesWhatItCanReadOfAWebhook(t *testing.T) {
	for name, unreadable := range map[string]string{
		"a status with a broken time": change("messages", object{"statuses": list{object{"id": "w1", "status": "delivered", "timestamp": "soon"}}}),
		"a message that is no object": change("messages", object{"messages": list{7}}),
		"a change that is no object":  change("messages", "not an object"),
	} {
		t.Run(name, func(t *testing.T) {
			each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
				want := verified(&v1.WhatsAppEvents{Updates: []*v1.WhatsAppUpdate{textUpdate(exampleNumber)}})
				want.Incomplete = true
				same(t, want, webhook(t, executor, together(t, unreadable, example(t, "message_text"))))
			})
		})
	}
	t.Run("nothing at all", func(t *testing.T) {
		each(t, nil, func(t *testing.T, executor integrations.Executor, _ *graph) {
			same(t, verified(nil), webhook(t, executor, `{"object":"whatsapp_business_account"}`))
		})
	})
}
