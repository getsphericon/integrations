// Package postgres imports people from a table or a view of a PostgreSQL database, in transactions that the server
// holds to reading, and keeps a Warehouse feed in a schema of one.
package postgres

import (
	"cmp"
	_ "embed"
	"net"
	"strconv"
	"strings"
	"time"

	"code.dny.dev/ssrf"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/databaseaccess"
	"google.golang.org/protobuf/types/known/durationpb"
)

//go:embed postgres.png
var logo string

const (
	ID              = "postgres"
	SettingsVersion = 1

	customersStream = "customers"

	hostSetting        = "host"
	portSetting        = "port"
	databaseSetting    = "database"
	userSetting        = "username"
	passwordSetting    = "password"
	tlsSetting         = "tls"
	certificateSetting = "caCertificate"
	// Only a feed needs it.
	schemaSetting = "schema"

	tableParameter   = "table"
	columnsParameter = "columns"

	defaultPort = "5432"

	// The maximum length of an account's id.
	maxAccountID = 255
	// The bytes of a name that PostgreSQL keeps.
	maxName = 63
)

// The ways a connection is secured.
const (
	tlsVerified   = "verify"
	tlsUnverified = "unverified"
	tlsDisabled   = "disable"
)

type Adapter struct {
	allowPrivate bool
	guard        *ssrf.Guardian
}

// New refuses a database at a private address, which a member types, unless allowPrivate is set.
// Only then may a connection to such an address go without TLS.
func New(allowPrivate bool) integrations.Provider {
	adapter := &Adapter{allowPrivate: allowPrivate, guard: ssrf.New(ssrf.WithAnyPort())}
	return integrations.Provider{Manifest: adapter.Manifest(), Connection: adapter, ImportStreams: adapter, WarehouseFeed: adapter}
}

func (a *Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "PostgreSQL", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:     v1.Maturity_MATURITY_BETA,
		Categories:   []*v1.Category{integrations.CategoryDatabase()},
		Capabilities: []v1.Capability{v1.Capability_CAPABILITY_WAREHOUSE_FEED},
		DataSource: &v1.DataSourceDefinition{
			ImportStreams: []*v1.ImportStream{{
				Id: customersStream, DisplayName: "People", Reader: v1.ImportReader_IMPORT_READER_CUSTOMERS, SyncModes: []string{"manual", "all"},
				ReadsChanges: true, ReconcileInterval: durationpb.New(15 * time.Minute), ParametersSchemaJson: peopleSchema,
			}},
		},
		Description:      "Import people from a table or a view of your PostgreSQL database, or keep a copy of your events, contacts and orders there for your own reports.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/postgres",
		SetupSections: []*v1.SetupSection{
			{Title: "To import people, create a view", Body: "Name its columns id (unique, never empty), email, phone, first_name, last_name, locale and updated_at. The id and updated_at are required. updated_at must change with every change you want to see here, to the time of that change: use timestamptz, or keep the time in UTC. Add further columns for data of your own. A table that already has these names works too, a materialized view does not."},
			{Title: "To import consent", Body: "For consent to marketing email, add a text column email_subscription that holds subscribed for people who agreed, unsubscribed for those who refused after that, and nothing for those who never answered. An email_subscription_at column can hold the time of the answer."},
			{Title: "Create a user", Body: "Run CREATE ROLE sync LOGIN PASSWORD '…'; and let it read the view: GRANT USAGE ON SCHEMA public TO sync; GRANT SELECT ON contacts_sync TO sync; with the names you chose. Do not use the owner of the database."},
			{Title: "To keep a copy, create a schema", Body: "Run CREATE SCHEMA feed; GRANT USAGE, CREATE ON SCHEMA feed TO sync; and enter the schema below. It needs PostgreSQL " + strconv.Itoa(oldestServer) + " or later. For whoever reads the copy run GRANT USAGE ON SCHEMA feed TO analyst; and then, signed in as sync, ALTER DEFAULT PRIVILEGES IN SCHEMA feed GRANT SELECT ON TABLES TO analyst;"},
			{Title: "Allow the connection", Body: "Let the server that runs this app through the database's firewall. If your host signs its certificate itself, paste its CA certificate."},
		},
		AccountSchemaJson: a.accountSchema(),
	}
}

func (a *Adapter) accountSchema() string {
	unencrypted := ""
	if a.allowPrivate {
		unencrypted = `,{"const":"disable","title":"No encryption (private network only)"}`
	}
	return `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["host","port","database","username","password","tls"],"x-identity":["host","port","database"],"properties":{` +
		`"host":{"type":"string","title":"Host","description":"The server's name or IP address only, such as db.example.com.","minLength":1,"maxLength":253},` +
		`"port":{"type":"string","title":"Port","description":"Usually 5432. A connection pooler often has a port of its own.","default":"5432","pattern":"^[1-9][0-9]{0,4}$"},` +
		`"database":{"type":"string","title":"Database","description":"The name of the database.","minLength":1,"maxLength":63},` +
		`"username":{"type":"string","title":"Username","description":"A user with no more rights than the guide gives it.","minLength":1,"maxLength":255},` +
		`"password":{"type":"string","title":"Password","description":"The password of that database user.","minLength":1,"maxLength":1000,"writeOnly":true},` +
		`"tls":{"type":"string","title":"Encryption","description":"Keep the certificate check on. Without it, someone on the network path can pose as your database.","default":"verify","oneOf":[{"const":"verify","title":"TLS, check the certificate"},{"const":"unverified","title":"TLS, do not check the certificate"}` + unencrypted + `]},` +
		`"caCertificate":{"type":"string","title":"CA certificate","description":"The PEM certificate your database host gives for its own authority. Leave it blank if the certificate is publicly trusted.","maxLength":16384},` +
		`"schema":{"type":"string","title":"Schema for a copy","description":"The schema that keeps a copy of your data, such as feed. Leave it blank if you only import.","maxLength":63}}}`
}

const peopleSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["table"],"properties":{` +
	`"table":{"type":"string","title":"Table or view","description":"Its name as in the database, with the schema if it is not public, such as crm.contacts_sync.","minLength":1,"maxLength":127},` +
	`"columns":{"type":"string","title":"Further columns","description":"Names of the other columns to import, separated by commas, such as plan, seats. No other column is ever read.","maxLength":2000}}}`

type account struct {
	host, database, user, password, tls, certificate, schema string
	port                                                     uint16
}

// accountOf reads the settings. The answer is false when they cannot name a database.
func (a *Adapter) accountOf(credentials map[string]string) (account, bool) {
	out := account{
		database: credentials[databaseSetting], user: credentials[userSetting], password: credentials[passwordSetting],
		tls: credentials[tlsSetting], certificate: credentials[certificateSetting], schema: credentials[schemaSetting],
	}
	port, err := strconv.ParseUint(cmp.Or(credentials[portSetting], defaultPort), 10, 16)
	if err != nil || port == 0 {
		return account{}, false
	}
	out.port = uint16(port)
	var ok bool
	if out.host, ok = databaseaccess.Host(credentials[hostSetting]); !ok {
		return account{}, false
	}
	for _, value := range []string{out.database, out.user, out.password} {
		// The start of a session is a list of values that end in a zero byte.
		if value == "" || strings.ContainsRune(value, 0) {
			return account{}, false
		}
	}
	switch out.tls {
	case tlsVerified, tlsUnverified:
	case tlsDisabled:
		if !a.allowPrivate {
			return account{}, false
		}
	default:
		return account{}, false
	}
	return out, len(out.id()) <= maxAccountID
}

// takesFeed tells whether the settings name a schema.
func (a account) takesFeed() bool {
	return a.schema != "" && len(a.schema) <= maxName && !strings.ContainsRune(a.schema, 0)
}

// id names the database, and stays the same when its user or password is replaced.
func (a account) id() string {
	return net.JoinHostPort(a.host, strconv.Itoa(int(a.port))) + "/" + a.database
}
