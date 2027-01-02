package integrationstest

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

// VersionedMailProviderID identifies the VersionedMail adapter.
const VersionedMailProviderID = "fixture-versioned-mail"

// VersionedMail is an offline email adapter with two settings versions, which stands for an adapter
// across releases: it reads both and the caller writes the one it was built with. Version 2 renames
// the account's `key` to `apiKey` and the sender's `from` to `mailbox`; every other value is the
// same. It sends, is checked and lists the sending pools of an account.
type VersionedMail struct {
	written    uint32
	mu         sync.Mutex
	deliveries []VersionedDelivery
}

// VersionedDelivery is one send, with the account and sender as the adapter read them.
type VersionedDelivery struct {
	Version                  uint32
	Server, Key, Address, To string
}

// NewVersionedMail returns the adapter for a caller that writes version 1 or 2.
func NewVersionedMail(written uint32) *VersionedMail { return &VersionedMail{written: written} }

// Deliveries returns the sends so far, in order.
func (p *VersionedMail) Deliveries() []VersionedDelivery {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.deliveries)
}

// versionedNames are the names each version gives the values that version 2 renamed.
var versionedNames = map[uint32]struct{ key, address string }{
	1: {key: "key", address: "from"},
	2: {key: "apiKey", address: "mailbox"},
}

// versionedSchemas are the settings schemas of each version: the account's and the sender's.
var versionedSchemas = map[uint32]struct{ account, sender string }{
	1: {
		account: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["server","key"],"x-identity":["server"],"properties":{"server":{"type":"string","title":"Server"},"key":{"type":"string","title":"API key","writeOnly":true}}}`,
		sender:  `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["from"],"x-identity":["from"],"x-sender-name":"byline","properties":{"from":{"type":"string","title":"From address"},"byline":{"type":"string","title":"From name"},"pool":{"type":"string","title":"Sending pool","x-options":{"source":"pools"}}}}`,
	},
	2: {
		account: `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["server","apiKey"],"x-identity":["server"],"properties":{"server":{"type":"string","title":"Server"},"apiKey":{"type":"string","title":"API key","writeOnly":true}}}`,
		sender:  `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["mailbox"],"x-identity":["mailbox"],"x-sender-name":"byline","properties":{"mailbox":{"type":"string","title":"From address"},"byline":{"type":"string","title":"From name"},"pool":{"type":"string","title":"Sending pool","x-options":{"source":"pools"}}}}`,
	},
}

func (p *VersionedMail) Provider() integrations.Provider {
	return integrations.Provider{Manifest: p.Manifest(), Email: p, Options: p, Connection: p, Settings: p}
}

func (p *VersionedMail) Manifest() *v1.ProviderManifest {
	schemas := versionedSchemas[p.written]
	return &v1.ProviderManifest{
		ProviderId: VersionedMailProviderID, DisplayName: "Fixture versioned mail",
		SettingsVersion: p.written, SettingsVersionsRead: []uint32{1, 2},
		Maturity:          v1.Maturity_MATURITY_STABLE,
		Capabilities:      []v1.Capability{v1.Capability_CAPABILITY_EMAIL_SEND},
		AccountSchemaJson: schemas.account,
		UseSchemasJson:    map[string]string{v1.Capability_CAPABILITY_EMAIL_SEND.String(): schemas.sender},
	}
}

// read translates account settings of version to the present form.
func (p *VersionedMail) read(version uint32, account map[string]string) (server, key string) {
	return account["server"], account[versionedNames[version].key]
}

func (p *VersionedMail) CheckConnection(_ context.Context, req *v1.CheckConnectionRequest) (*v1.CheckConnectionResponse, error) {
	if _, key := p.read(req.GetAccount().GetSettingsVersion(), req.GetAccount().GetCredentials().GetValues()); key == "" {
		return &v1.CheckConnectionResponse{Access: v1.CheckState_CHECK_STATE_UNAVAILABLE, Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	return &v1.CheckConnectionResponse{
		Access:   v1.CheckState_CHECK_STATE_AVAILABLE,
		Features: []*v1.FeatureCheck{{Capability: v1.Capability_CAPABILITY_EMAIL_SEND, Availability: v1.CheckState_CHECK_STATE_AVAILABLE}},
	}, nil
}

func (p *VersionedMail) ListOptions(_ context.Context, req *v1.ListOptionsRequest) (*v1.ListOptionsResponse, error) {
	if _, key := p.read(req.GetAccount().GetSettingsVersion(), req.GetAccount().GetCredentials().GetValues()); key == "" || req.GetSource() != "pools" {
		return &v1.ListOptionsResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	return &v1.ListOptionsResponse{Options: []*v1.ResourceOption{{Value: "shared", Label: "Shared pool"}}}, nil
}

func (p *VersionedMail) SendEmail(_ context.Context, req *v1.SendEmailRequest) (*v1.SendEmailResponse, error) {
	server, key := p.read(req.GetAccount().GetSettingsVersion(), req.GetAccount().GetCredentials().GetValues())
	if key == "" {
		return &v1.SendEmailResponse{Result: &v1.SendResult{
			Outcome: v1.SendOutcome_SEND_OUTCOME_REFUSED, Diagnostic: v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED,
			FailureKind: v1.FailureKind_FAILURE_KIND_AUTHENTICATION,
		}}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deliveries = append(p.deliveries, VersionedDelivery{
		Version: req.GetAccount().GetSettingsVersion(), Server: server, Key: key,
		Address: req.GetSettings()[versionedNames[req.GetAccount().GetSettingsVersion()].address], To: req.GetEnvelopeTo()[0],
	})
	return &v1.SendEmailResponse{Result: &v1.SendResult{Outcome: v1.SendOutcome_SEND_OUTCOME_ACCEPTED}, MessageId: req.GetEnvelopeTo()[0]}, nil
}

func (p *VersionedMail) MigrateSettings(_ context.Context, req *v1.MigrateSettingsRequest) (*v1.MigrateSettingsResponse, error) {
	from, to := versionedNames[req.GetSettingsVersion()], versionedNames[req.GetToVersion()]
	before, after := from.key, to.key
	if req.GetCapability() != v1.Capability_CAPABILITY_UNSPECIFIED {
		before, after = from.address, to.address
	}
	settings := maps.Clone(req.GetSettings())
	value, ok := settings[before]
	if !ok {
		return &v1.MigrateSettingsResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_SETUP_REQUIRED}}, nil
	}
	delete(settings, before)
	settings[after] = value
	return &v1.MigrateSettingsResponse{Settings: settings}, nil
}
