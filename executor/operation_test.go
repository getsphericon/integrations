package executor_test

import (
	"context"
	"errors"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/getsphericon/integrations"
	"github.com/getsphericon/integrations/executor"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/integrationstest"
	"github.com/getsphericon/integrations/warehouse"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// everyOperation has the method of every operation, answers each with nothing done and records it.
type everyOperation struct {
	calls *calls
	// silent makes every method return no answer and no error.
	silent bool
}

type calls struct {
	mu    sync.Mutex
	names []string
}

// take returns the operations recorded since the last take.
func (c *calls) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	names := c.names
	c.names = nil
	return names
}

func answered[Response any](p everyOperation, operation string, response *Response) (*Response, error) {
	p.calls.mu.Lock()
	defer p.calls.mu.Unlock()
	p.calls.names = append(p.calls.names, operation)
	if p.silent {
		return nil, nil
	}
	return response, nil
}

// direct is the provider of directManifest.
func (p everyOperation) direct() integrations.Provider {
	return integrations.Provider{
		Manifest: directManifest(),
		SMS:      p, Email: p, WhatsApp: p, WhatsAppTemplates: p, MobilePush: p, Telegram: p, Callbacks: p, Hooks: p, OAuth: p,
		ConsentForms: p, ImportStreams: p, Topics: p, Notifications: p, AdAudiences: p, AdSpend: p, WarehouseFeed: p, Options: p, Connection: p, Settings: p,
	}
}

// forwarded is the provider of forwardedManifest.
func (p everyOperation) forwarded() integrations.Provider {
	return integrations.Provider{Manifest: forwardedManifest(), EventSource: p, Connection: p, Settings: p}
}

func accepted() *v1.SendResult {
	return &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}
}

func (p everyOperation) CheckConnection(context.Context, *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	return answered(p, "CheckConnection", &v1.CheckConnectionResponse{})
}

func (p everyOperation) SendSMS(context.Context, *v1.SendSMSRequest) (*v1.SendSMSResponse, error) {
	return answered(p, "SendSMS", &v1.SendSMSResponse{Result: accepted(), MessageId: "1"})
}

func (p everyOperation) SendEmail(context.Context, *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	return answered(p, "SendEmail", &v1.SendEmailResponse{Result: accepted()})
}

func (p everyOperation) SendWhatsApp(context.Context, *v1.SendWhatsAppRequest) (*v1.SendWhatsAppResponse, error) {
	return answered(p, "SendWhatsApp", &v1.SendWhatsAppResponse{Result: accepted(), MessageId: "1"})
}

func (p everyOperation) ListWhatsAppTemplates(context.Context, *v1.ListWhatsAppTemplatesRequest) (*v1.ListWhatsAppTemplatesResponse, error) {
	return answered(p, "ListWhatsAppTemplates", &v1.ListWhatsAppTemplatesResponse{})
}

func (p everyOperation) SendMobilePush(context.Context, *v1.SendMobilePushRequest) (*v1.SendMobilePushResponse, error) {
	return answered(p, "SendMobilePush", &v1.SendMobilePushResponse{Result: accepted(), MessageId: "1"})
}

func (p everyOperation) SendTelegram(context.Context, *v1.SendTelegramRequest) (*v1.SendTelegramResponse, error) {
	return answered(p, "SendTelegram", &v1.SendTelegramResponse{Result: accepted(), MessageId: "1"})
}

func (p everyOperation) AcknowledgeTelegram(context.Context, *v1.AcknowledgeTelegramRequest) (*v1.AcknowledgeTelegramResponse, error) {
	return answered(p, "AcknowledgeTelegram", &v1.AcknowledgeTelegramResponse{Result: accepted()})
}

func (p everyOperation) ListOptions(context.Context, *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	return answered(p, "ListOptions", &v1.ListOptionsResponse{})
}

func (p everyOperation) ListConsentForms(context.Context, *v1.ListConsentFormsRequest) (*v1.ListConsentFormsResponse, error) {
	return answered(p, "ListConsentForms", &v1.ListConsentFormsResponse{})
}

func (p everyOperation) OAuth(context.Context, *v1.OAuthRequest) (*v1.OAuthResponse, error) {
	return answered(p, "OAuth", &v1.OAuthResponse{})
}

func (p everyOperation) ReadImportPage(context.Context, *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	return answered(p, "ReadImportPage", &v1.ReadImportPageResponse{})
}

func (p everyOperation) SetTopicSubscription(context.Context, *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	return answered(p, "TopicSubscription", &v1.TopicSubscriptionResponse{})
}

func (p everyOperation) NormalizeEventSource(context.Context, *v1.NormalizeEventSourceRequest) (*v1.NormalizeEventSourceResponse, error) {
	return answered(p, "NormalizeEventSource", &v1.NormalizeEventSourceResponse{})
}

func (p everyOperation) ResolveNotification(context.Context, *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	return answered(p, "ResolveNotification", &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND}})
}

func (p everyOperation) VerifyCallback(context.Context, *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	return answered(p, "VerifyCallback", &v1.VerifyCallbackResponse{})
}

func (p everyOperation) ConfigureHook(context.Context, *v1.ConfigureHookRequest) (*v1.ConfigureHookResponse, error) {
	return answered(p, "ConfigureHook", &v1.ConfigureHookResponse{})
}

func (p everyOperation) InspectHook(context.Context, *v1.InspectHookRequest) (*v1.InspectHookResponse, error) {
	return answered(p, "InspectHook", &v1.InspectHookResponse{})
}

func (p everyOperation) MigrateSettings(_ context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	return answered(p, "MigrateSettings", &v1.MigrateSettingsResponse{Settings: req.GetSettings()})
}

func (p everyOperation) ReadAdAudience(context.Context, *v1.ReadAdAudienceRequest) (*v1.ReadAdAudienceResponse, error) {
	return answered(p, "ReadAdAudience", &v1.ReadAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_READY})
}

func (p everyOperation) DeleteAdAudience(context.Context, *v1.DeleteAdAudienceRequest) (*v1.DeleteAdAudienceResponse, error) {
	return answered(p, "DeleteAdAudience", &v1.DeleteAdAudienceResponse{})
}

func (p everyOperation) ReadAdSpend(context.Context, *v1.ReadAdSpendRequest) (*v1.ReadAdSpendResponse, error) {
	return answered(p, "ReadAdSpend", &v1.ReadAdSpendResponse{Complete: true})
}

func (p everyOperation) ReplaceAdAudience(_ context.Context, _ *v1.AdAudienceTarget, members integrations.AdAudienceList) (*v1.ReplaceAdAudienceResponse, error) {
	for _, err := range members {
		if err != nil {
			return nil, err
		}
	}
	return answered(p, "ReplaceAdAudience", &v1.ReplaceAdAudienceResponse{State: v1.AdAudienceState_AD_AUDIENCE_STATE_TOO_SMALL})
}

func (p everyOperation) LoadWarehouseTable(
	_ context.Context, _ *v1.WarehouseTableTarget, removals integrations.WarehouseRemovalList, rows integrations.WarehouseRowList,
) (*v1.LoadWarehouseTableResponse, error) {
	for _, err := range removals {
		if err != nil {
			return nil, err
		}
	}
	for _, err := range rows {
		if err != nil {
			return nil, err
		}
	}
	return answered(p, "LoadWarehouseTable", &v1.LoadWarehouseTableResponse{})
}

func (p everyOperation) SwapWarehouseTable(context.Context, *v1.WarehouseTableTarget) (*v1.SwapWarehouseTableResponse, error) {
	return answered(p, "SwapWarehouseTable", &v1.SwapWarehouseTableResponse{})
}

// directManifest declares every operation but the one of a source whose events arrive already
// authenticated, which forwardedManifest declares. Both read settings versions 1 and 2 and write 2.
func directManifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "direct", DisplayName: "Direct", SettingsVersion: 2, SettingsVersionsRead: []uint32{1, 2},
		Capabilities: []v1.Capability{
			v1.Capability_CAPABILITY_SMS_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK, v1.Capability_CAPABILITY_TELEGRAM_BOT,
			v1.Capability_CAPABILITY_EMAIL_SEND, v1.Capability_CAPABILITY_WHATSAPP_SEND, v1.Capability_CAPABILITY_WHATSAPP_TEMPLATES,
			v1.Capability_CAPABILITY_MOBILE_PUSH_SEND, v1.Capability_CAPABILITY_HOOK_SETUP,
			v1.Capability_CAPABILITY_WAREHOUSE_FEED,
		},
		AccountSchemaJson: `{}`,
		Oauth:             &v1.OAuthSetup{},
		AdAudiences:       &v1.AdAudienceDefinition{},
		AdSpend:           &v1.AdSpendDefinition{Permission: "read"},
		DataSource: &v1.DataSourceDefinition{
			ReceiveEvents: &v1.EventReception{
				Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT, NotificationReferences: true, AccountConsentForms: true,
			},
			SubscriptionTopics: []*v1.SubscriptionTopic{{Id: "orders", DisplayName: "Orders"}},
			ImportStreams: []*v1.ImportStream{{
				Id: "customers", DisplayName: "Customers", SyncModes: []string{"full"}, Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS,
			}},
		},
	}
}

func forwardedManifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: "forwarded", DisplayName: "Forwarded", SettingsVersion: 2, SettingsVersionsRead: []uint32{1, 2},
		DataSource: &v1.DataSourceDefinition{ReceiveEvents: &v1.EventReception{Mode: v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED}},
	}
}

// operationExecutors are the Registry of providers and a client of it.
func operationExecutors(t *testing.T, providers ...integrations.Provider) map[string]integrations.Executor {
	t.Helper()
	registry := executor.NewRegistry()
	for _, provider := range providers {
		if err := registry.Register(provider); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]integrations.Executor{"embedded": registry, "remote": integrationstest.Remote(t, registry)}
}

type operationCall func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error)

// operationCalls ask for each operation by the name of its RPC, with the least it takes beside its account.
var operationCalls = map[string]operationCall{
	"CheckConnection": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.CheckConnection(ctx, &v1.CheckConnectionRequest{Account: account})
	},
	"SendSMS": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.SendSMS(ctx, &v1.SendSMSRequest{Account: account})
	},
	"SendEmail": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.SendEmail(ctx, &v1.SendEmailRequest{Account: account, Mime: []byte("x"), EnvelopeFrom: "a@example.com", EnvelopeTo: []string{"b@example.com"}})
	},
	"SendWhatsApp": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.SendWhatsApp(ctx, &v1.SendWhatsAppRequest{Account: account, To: "+15005550006", Template: &v1.WhatsAppTemplate{Name: "news", Language: "en"}})
	},
	"ListWhatsAppTemplates": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.ListWhatsAppTemplates(ctx, &v1.ListWhatsAppTemplatesRequest{Account: account})
	},
	"SendMobilePush": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.SendMobilePush(ctx, &v1.SendMobilePushRequest{Account: account, To: "1", Title: "News", Text: "Hello"})
	},
	"SendTelegram": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.SendTelegram(ctx, &v1.SendTelegramRequest{Account: account, ChatId: "1"})
	},
	"AcknowledgeTelegram": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.AcknowledgeTelegram(ctx, &v1.AcknowledgeTelegramRequest{Account: account, CallbackId: "1"})
	},
	"ListOptions": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.ListOptions(ctx, &v1.ListOptionsRequest{Account: account, Source: "senders"})
	},
	"ListConsentForms": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.ListConsentForms(ctx, &v1.ListConsentFormsRequest{Account: account})
	},
	"OAuth": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.OAuth(ctx, &v1.OAuthRequest{Account: account, Operation: &v1.OAuthRequest_Refresh{Refresh: &v1.OAuthRefresh{}}})
	},
	"ReadImportPage": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.ReadImportPage(ctx, &v1.ReadImportPageRequest{Account: account, StreamId: "customers", SyncMode: "full"})
	},
	"TopicSubscription": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.SetTopicSubscription(ctx, &v1.TopicSubscriptionRequest{Account: account, TopicId: "orders", Url: "https://example.com/receive"})
	},
	"NormalizeEventSource": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.NormalizeEventSource(ctx, &v1.NormalizeEventSourceRequest{ProviderId: account.GetProviderId(), SettingsVersion: account.GetSettingsVersion(), Body: []byte("{}")})
	},
	"ResolveNotification": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.ResolveNotification(ctx, &v1.ResolveNotificationRequest{Account: account, Reference: &v1.NotificationReference{Kind: "order", Id: "1", DeliveryId: "1"}})
	},
	"VerifyCallback": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.VerifyCallback(ctx, &v1.VerifyCallbackRequest{Account: account})
	},
	"ConfigureHook": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.ConfigureHook(ctx, &v1.ConfigureHookRequest{Account: account, Action: v1.HookAction_HOOK_ACTION_REGISTER, Url: "https://example.com/receive"})
	},
	"InspectHook": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.InspectHook(ctx, &v1.InspectHookRequest{Account: account})
	},
	"ReadAdAudience": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.ReadAdAudience(ctx, &v1.ReadAdAudienceRequest{Account: account, Name: "Buyers", ExternalId: "1"})
	},
	"ReadAdSpend": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.ReadAdSpend(ctx, &v1.ReadAdSpendRequest{Account: account, FirstDay: "2026-11-01", LastDay: "2026-11-01"})
	},
	"DeleteAdAudience": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.DeleteAdAudience(ctx, &v1.DeleteAdAudienceRequest{Account: account, Name: "Buyers", ExternalId: "1"})
	},
	"MigrateSettings": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		// A migration goes to the version written, so the other one read is where it comes from.
		version := account.GetSettingsVersion()
		if version == 2 {
			version = 1
		}
		return executor.MigrateSettings(ctx, &v1.MigrateSettingsRequest{ProviderId: account.GetProviderId(), SettingsVersion: version, ToVersion: 2})
	},
	"ReplaceAdAudience": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.ReplaceAdAudience(ctx, &v1.AdAudienceTarget{
			Account: account, Name: "Buyers",
		}, func(func(*v1.AdAudienceMember, error) bool) {})
	},
	"LoadWarehouseTable": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.LoadWarehouseTable(ctx, &v1.WarehouseTableTarget{
			Account: account, Feed: "example-feed", Table: warehouse.Tables()[0],
		}, nil, nil)
	},
	"SwapWarehouseTable": func(ctx context.Context, executor integrations.Executor, account *v1.Account) (proto.Message, error) {
		return executor.SwapWarehouseTable(ctx, &v1.WarehouseTableTarget{
			Account: account, Feed: "example-feed", Table: warehouse.Tables()[0],
			Reload: &v1.WarehouseReload{Name: "reload-1"},
		})
	},
}

// leastAccount is an account of the provider that has an operation, with the least the operation takes.
func leastAccount(operation string, version uint32) *v1.Account {
	account := &v1.Account{ProviderId: "direct", SettingsVersion: version, Access: integrations.ByCredentials(nil)}
	switch operation {
	case "NormalizeEventSource":
		account.ProviderId = "forwarded"
	case "VerifyCallback":
		account.Access = nil
	case "OAuth":
		account.Id, account.Access = "store", &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{}}
	default:
		if slices.Contains(readByID, operation) {
			account.Id = "store"
		}
	}
	return account
}

// readByID are the operations whose adapter works on an account by its id.
var readByID = []string{
	"ListConsentForms", "ResolveNotification", "ReadImportPage", "TopicSubscription",
	"ReplaceAdAudience", "ReadAdAudience", "DeleteAdAudience", "ReadAdSpend",
}

// unsupported tells whether an answer says that the provider does not offer the operation.
func unsupported(response proto.Message) bool {
	switch response := response.(type) {
	case interface{ GetResult() *v1.SendResult }:
		return response.GetResult().GetDiagnostic() == v1.Diagnostic_DIAGNOSTIC_UNSUPPORTED_PROVIDER
	case interface{ GetIssue() *v1.Issue }:
		return response.GetIssue().GetKind() == v1.IssueKind_ISSUE_KIND_UNSUPPORTED
	case interface{ GetOutcome() v1.CallbackOutcome }:
		return response.GetOutcome() == v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED
	default:
		return false
	}
}

// invalid tells whether a call was answered as a bad request. A send is refused, since an error would
// leave its acceptance unknown.
func invalid(response proto.Message, err error, diagnostic v1.Diagnostic) bool {
	switch response := response.(type) {
	case interface{ GetResult() *v1.SendResult }:
		return err == nil && response.GetResult().GetOutcome() == v1.SendOutcome_SEND_OUTCOME_REFUSED && response.GetResult().GetDiagnostic() == diagnostic
	case *v1.VerifyCallbackResponse:
		return err == nil && response.GetOutcome() == v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED
	default:
		return errors.Is(err, integrations.ErrInvalidRequest)
	}
}

// A new RPC joins the table, and with it every test below.
func TestTheTableHoldsEveryOperation(t *testing.T) {
	want := []string{}
	for _, method := range v1.ExecutorV6Service_ServiceDesc.Methods {
		if method.MethodName != "ListProviders" {
			want = append(want, method.MethodName)
		}
	}
	for _, stream := range v1.ExecutorV6Service_ServiceDesc.Streams {
		want = append(want, stream.StreamName)
	}
	slices.Sort(want)
	if got := slices.Sorted(maps.Keys(operationCalls)); !slices.Equal(got, want) {
		t.Errorf("the table holds %v, the contract %v", got, want)
	}
}

func TestABadRequestReachesNoAdapter(t *testing.T) {
	adapter := everyOperation{calls: &calls{}}
	for mode, executor := range operationExecutors(t, adapter.direct(), adapter.forwarded()) {
		for operation, call := range operationCalls {
			nobody := leastAccount(operation, 2)
			nobody.ProviderId = ""
			for name, account := range map[string]*v1.Account{"a settings version": leastAccount(operation, 0), "a provider": nobody} {
				response, err := call(t.Context(), executor, account)
				if got := adapter.calls.take(); len(got) != 0 || !invalid(response, err, v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST) {
					t.Errorf("%s, %s without %s reached %v and answered %v, %v", mode, operation, name, got, response, err)
				}
			}
		}
	}
}

func TestAnOperationTakesOnlyTheAccessItUses(t *testing.T) {
	const none, credentials, oauth, client = "no access", "credentials", "OAuth", "an OAuth client"
	takes := func(operation, access string, named bool) bool {
		switch {
		case operation == "OAuth":
			return access == client && named
		case operation == "VerifyCallback":
			return access == none || access == credentials || (access == client && named)
		case access == credentials:
			return named || !slices.Contains(readByID, operation)
		default:
			return access == oauth && named
		}
	}
	adapter := everyOperation{calls: &calls{}}
	for mode, executor := range operationExecutors(t, adapter.direct()) {
		for operation, call := range operationCalls {
			if operation == "NormalizeEventSource" || operation == "MigrateSettings" {
				continue
			}
			for _, access := range []string{none, credentials, oauth, client} {
				for _, id := range []string{"", "store"} {
					account := &v1.Account{ProviderId: "direct", SettingsVersion: 2, Id: id}
					switch access {
					case credentials:
						account.Access = integrations.ByCredentials(map[string]string{"key": "example"})
					case oauth:
						account.Access = &v1.Account_Oauth{Oauth: &v1.OAuthAccess{AccessToken: "example"}}
					case client:
						account.Access = &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientId: "example"}}
					}
					response, err := call(t.Context(), executor, account)
					got := adapter.calls.take()
					if takes(operation, access, id != "") {
						if err != nil || !slices.Equal(got, []string{operation}) {
							t.Errorf("%s, %s with %s and the id %q reached %v: %v", mode, operation, access, id, got, err)
						}
					} else if len(got) != 0 || !invalid(response, err, v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST) {
						t.Errorf("%s, %s with %s and the id %q reached %v and answered %v, %v", mode, operation, access, id, got, response, err)
					}
				}
			}
		}
	}
}

func TestACallbackOfAnAppCarriesNoSettings(t *testing.T) {
	adapter := everyOperation{calls: &calls{}}
	account := &v1.Account{
		ProviderId: "direct", SettingsVersion: 2, Id: "store",
		Access: &v1.Account_OauthClient{OauthClient: &v1.OAuthClient{ClientSecret: "example"}},
	}
	for mode, executor := range operationExecutors(t, adapter.direct()) {
		response, err := executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{Account: account, Settings: map[string]string{"key": "example"}})
		if got := adapter.calls.take(); len(got) != 0 || !invalid(response, err, v1.Diagnostic_DIAGNOSTIC_INVALID_REQUEST) {
			t.Errorf("%s: reached %v and answered %v, %v", mode, got, response, err)
		}
	}
}

func TestARequestIsBoundedAlikeEmbeddedAndRemote(t *testing.T) {
	adapter := everyOperation{calls: &calls{}}
	for mode, executor := range operationExecutors(t, adapter.direct(), adapter.forwarded()) {
		for name, tc := range map[string]struct {
			fits int
			call func(size int) (proto.Message, error)
		}{
			"an SMS": {255 << 10, func(size int) (proto.Message, error) {
				return executor.SendSMS(t.Context(), &v1.SendSMSRequest{Account: &v1.Account{ProviderId: "direct", SettingsVersion: 2, Access: integrations.ByCredentials(nil)}, Body: strings.Repeat("a", size)})
			}},
			"a search": {255 << 10, func(size int) (proto.Message, error) {
				return executor.ListOptions(t.Context(), &v1.ListOptionsRequest{
					Account: &v1.Account{ProviderId: "direct", SettingsVersion: 2, Access: integrations.ByCredentials(nil)}, Source: "senders", Search: strings.Repeat("a", size),
				})
			}},
			"settings to translate": {255 << 10, func(size int) (proto.Message, error) {
				return executor.MigrateSettings(t.Context(), &v1.MigrateSettingsRequest{
					ProviderId: "direct", SettingsVersion: 1, ToVersion: 2, Settings: map[string]string{"key": strings.Repeat("a", size)},
				})
			}},
			"an email": {integrations.MaxEmailMIMEBytes, func(size int) (proto.Message, error) {
				return executor.SendEmail(t.Context(), &v1.SendEmailRequest{
					Account: &v1.Account{ProviderId: "direct", SettingsVersion: 2, Access: integrations.ByCredentials(nil)}, Mime: make([]byte, size), EnvelopeFrom: "a@example.com", EnvelopeTo: []string{"b@example.com"},
				})
			}},
			"the body of a callback": {1 << 20, func(size int) (proto.Message, error) {
				return executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
					Account: &v1.Account{ProviderId: "direct", SettingsVersion: 2}, Body: make([]byte, size),
				})
			}},
			// The adapter sees no header it does not declare, and the bound counts them all the same.
			"the headers of a callback": {1<<20 + 200<<10, func(size int) (proto.Message, error) {
				return executor.VerifyCallback(t.Context(), &v1.VerifyCallbackRequest{
					Account: &v1.Account{ProviderId: "direct", SettingsVersion: 2}, Headers: []*v1.CallbackHeader{{Name: "X-Other", Values: [][]byte{make([]byte, size)}}},
				})
			}},
			"a delivery of events": {4<<20 - 1<<10, func(size int) (proto.Message, error) {
				return executor.NormalizeEventSource(t.Context(), &v1.NormalizeEventSourceRequest{
					ProviderId: "forwarded", SettingsVersion: 2, Body: make([]byte, size),
				})
			}},
		} {
			if _, err := tc.call(tc.fits); err != nil || len(adapter.calls.take()) != 1 {
				t.Errorf("%s, %s of %d bytes was not taken: %v", mode, name, tc.fits, err)
			}
			response, err := tc.call(tc.fits + 100<<10)
			if got := adapter.calls.take(); len(got) != 0 || !invalid(response, err, v1.Diagnostic_DIAGNOSTIC_MESSAGE_TOO_LARGE) {
				t.Errorf("%s, %s past the bound reached %v: %v", mode, name, got, err)
			}
		}
	}
}

// A server may stand before an executor that does not look at an adapter's answer.
func TestAServerTakesNoAnswerForAFailure(t *testing.T) {
	provider := contractProvider{manifest: contractManifest(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT)}
	response, err := contractExecutors(t, provider)["unchecked server"].SendSMS(t.Context(), &v1.SendSMSRequest{Account: &v1.Account{ProviderId: "contract", SettingsVersion: 1, Access: integrations.ByCredentials(nil)}})
	if response != nil || err == nil {
		t.Errorf("answered %v, %v", response, err)
	}
}

func TestAnAdapterThatReturnsNothingHasFailed(t *testing.T) {
	adapter := everyOperation{calls: &calls{}, silent: true}
	for mode, executor := range operationExecutors(t, adapter.direct(), adapter.forwarded()) {
		for operation, call := range operationCalls {
			response, err := call(t.Context(), executor, leastAccount(operation, 2))
			if got := adapter.calls.take(); !slices.Equal(got, []string{operation}) || err == nil || response.ProtoReflect().IsValid() {
				t.Errorf("%s, %s reached %v and answered %v, %v", mode, operation, got, response, err)
			}
		}
	}
}

// A provider that declares nothing may still offer what a manifest has no word for.
func TestOnlyADeclaredOperationIsCalled(t *testing.T) {
	adapter := everyOperation{calls: &calls{}}
	undeclared := integrations.Provider{Manifest: bareManifest("direct"), Options: adapter, Connection: adapter, Settings: adapter}
	for mode, executor := range operationExecutors(t, undeclared, integrations.Provider{Manifest: bareManifest("forwarded"), Settings: adapter}) {
		for operation, call := range operationCalls {
			offered := slices.Contains([]string{"CheckConnection", "ListOptions", "MigrateSettings"}, operation)
			response, err := call(t.Context(), executor, leastAccount(operation, 2))
			if got := adapter.calls.take(); (len(got) != 0) != offered || err != nil || unsupported(response) == offered {
				t.Errorf("%s, %s reached %v and answered %v, %v", mode, operation, got, response, err)
			}
		}
	}
}

// bareManifest declares nothing under the id of one of the manifests above.
func bareManifest(id string) *v1.ProviderManifest {
	return &v1.ProviderManifest{
		ProviderId: id, DisplayName: "Bare", SettingsVersion: 2, SettingsVersionsRead: []uint32{1, 2}, DataSource: &v1.DataSourceDefinition{},
	}
}

func TestRegistrationRefusesAnAdapterWithoutItsDeclaration(t *testing.T) {
	adapter := everyOperation{calls: &calls{}}
	fields := reflect.TypeFor[integrations.Provider]()
	for i := range fields.NumField() {
		name := fields.Field(i).Name
		if name == "Manifest" {
			continue
		}
		provider := integrations.Provider{Manifest: bareManifest("direct"), Settings: adapter}
		reflect.ValueOf(&provider).Elem().Field(i).Set(reflect.ValueOf(adapter))
		err := executor.NewRegistry().Register(provider)
		unsaid := slices.Contains([]string{"Options", "Connection", "Settings"}, name)
		if (err == nil) != unsaid || (err != nil && !strings.Contains(err.Error(), "without declaring it")) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRegistrationRefusesADeclaredOperationWithoutItsAdapter(t *testing.T) {
	capability := func(capability v1.Capability) func(*v1.ProviderManifest) {
		return func(manifest *v1.ProviderManifest) { manifest.Capabilities = []v1.Capability{capability} }
	}
	events := func(mode v1.EventReceptionMode) func(*v1.ProviderManifest) {
		return func(manifest *v1.ProviderManifest) {
			manifest.DataSource.ReceiveEvents = &v1.EventReception{Mode: mode}
		}
	}
	for _, tc := range []struct {
		missing string
		declare func(*v1.ProviderManifest)
	}{
		{"SendSMS", capability(v1.Capability_CAPABILITY_SMS_SEND)},
		{"SendEmail", capability(v1.Capability_CAPABILITY_EMAIL_SEND)},
		{"SendWhatsApp", capability(v1.Capability_CAPABILITY_WHATSAPP_SEND)},
		{"ListWhatsAppTemplates", capability(v1.Capability_CAPABILITY_WHATSAPP_TEMPLATES)},
		{"SendMobilePush", capability(v1.Capability_CAPABILITY_MOBILE_PUSH_SEND)},
		{"CheckConnection", capability(v1.Capability_CAPABILITY_TELEGRAM_BOT)},
		{"ConfigureHook", capability(v1.Capability_CAPABILITY_HOOK_SETUP)},
		{"VerifyCallback", capability(v1.Capability_CAPABILITY_DELIVERY_CALLBACK)},
		{"VerifyCallback", func(m *v1.ProviderManifest) { m.InboundAdapters = []*v1.InboundAdapter{{Name: "relay"}} }},
		{"VerifyCallback", events(v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT)},
		{"NormalizeEventSource", events(v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED)},
		{"OAuth", func(m *v1.ProviderManifest) { m.Oauth = &v1.OAuthSetup{} }},
		{"MigrateSettings", func(m *v1.ProviderManifest) { m.SettingsVersionsRead = []uint32{1, 2} }},
		{"ReadImportPage", func(m *v1.ProviderManifest) {
			m.DataSource.ImportStreams = []*v1.ImportStream{{
				Id: "customers", DisplayName: "Customers", SyncModes: []string{"full"}, Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS,
			}}
		}},
		{"CheckConnection", func(m *v1.ProviderManifest) { m.AdAudiences, m.AccountSchemaJson = &v1.AdAudienceDefinition{}, `{}` }},
		{"LoadWarehouseTable", func(m *v1.ProviderManifest) {
			m.Capabilities, m.AccountSchemaJson = []v1.Capability{v1.Capability_CAPABILITY_WAREHOUSE_FEED}, `{}`
		}},
		{"SwapWarehouseTable", func(m *v1.ProviderManifest) {
			m.Capabilities, m.AccountSchemaJson = []v1.Capability{v1.Capability_CAPABILITY_WAREHOUSE_FEED}, `{}`
		}},
		{"CheckConnection", func(m *v1.ProviderManifest) {
			m.Capabilities, m.AccountSchemaJson = []v1.Capability{v1.Capability_CAPABILITY_WAREHOUSE_FEED}, `{}`
		}},
		{"warehouse feed requires an account", capability(v1.Capability_CAPABILITY_WAREHOUSE_FEED)},
		{"unknown capability", capability(v1.Capability_CAPABILITY_UNSPECIFIED)},
		{"unknown capability", capability(1000)},
	} {
		manifest := &v1.ProviderManifest{
			ProviderId: "bare", DisplayName: "Bare", SettingsVersion: 1, SettingsVersionsRead: []uint32{1}, DataSource: &v1.DataSourceDefinition{},
		}
		if err := executor.NewRegistry().Register(integrations.Provider{Manifest: manifest}); err != nil {
			t.Fatal(err)
		}
		tc.declare(manifest)
		if err := executor.NewRegistry().Register(integrations.Provider{Manifest: manifest}); err == nil || !strings.Contains(err.Error(), tc.missing) {
			t.Errorf("want a refusal that names %s, got %v", tc.missing, err)
		}
	}
}

func TestRegistrationNamesEveryMissingAdapter(t *testing.T) {
	err := errors.Join(executor.NewRegistry().Register(integrations.Provider{Manifest: directManifest()}),
		executor.NewRegistry().Register(integrations.Provider{Manifest: forwardedManifest()}))
	for operation := range operationCalls {
		// Any adapter may do without its choices, and says so by having no adapter for them.
		if named := err != nil && strings.Contains(err.Error(), "declares "+operation+" without"); named == (operation == "ListOptions") {
			t.Errorf("%s: %v", operation, err)
		}
	}
}

func TestAnOperationAnOlderRemoteLacksIsUnsupported(t *testing.T) {
	listener := bufconn.Listen(1 << 16)
	server := grpc.NewServer()
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///older", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	for operation, call := range operationCalls {
		if response, err := call(t.Context(), executor.NewRemote(conn), leastAccount(operation, 2)); err != nil || !unsupported(response) {
			t.Errorf("%s answered %v, %v", operation, response, err)
		}
	}
}

func TestNoOperationIsReplayedWhenItsAnswerIsLost(t *testing.T) {
	adapter := everyOperation{calls: &calls{}}
	registry := executor.NewRegistry()
	if err := errors.Join(registry.Register(adapter.direct()), registry.Register(adapter.forwarded())); err != nil {
		t.Fatal(err)
	}
	lost := status.Error(codes.Unavailable, "fixture dropped the response")
	remote := integrationstest.Remote(t, registry,
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			_, err := handler(ctx, req)
			return nil, errors.Join(lost, err)
		}),
		grpc.StreamInterceptor(func(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			return errors.Join(lost, handler(srv, unanswered{stream}))
		}))
	for operation, call := range operationCalls {
		_, err := call(t.Context(), remote, leastAccount(operation, 2))
		if got := adapter.calls.take(); !slices.Equal(got, []string{operation}) || status.Code(err) != codes.Unavailable {
			t.Errorf("%s reached %v and answered %v", operation, got, err)
		}
	}
}

// unanswered is a stream whose answer does not leave the server.
type unanswered struct{ grpc.ServerStream }

func (unanswered) SendMsg(any) error { return nil }
