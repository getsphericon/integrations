// Package clickhouse keeps a Warehouse feed in a ClickHouse database of the customer's own.
package clickhouse

import (
	"cmp"
	_ "embed"
	"net"
	"strconv"
	"strings"

	"code.dny.dev/ssrf"
	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/databaseaccess"
)

//go:embed clickhouse.png
var logo string

const (
	ID              = "clickhouse"
	SettingsVersion = 1

	hostSetting        = "host"
	portSetting        = "port"
	databaseSetting    = "database"
	userSetting        = "username"
	passwordSetting    = "password"
	certificateSetting = "caCertificate"

	defaultPort = "8443"

	// The maximum length of an account's id.
	maxAccountID = 255
)

type Adapter struct {
	allowPrivate bool
	guard        *ssrf.Guardian
}

// New refuses a server at a private address, which a member types, unless allowPrivate is set. TLS is on
// either way.
func New(allowPrivate bool) integrations.Provider {
	adapter := &Adapter{allowPrivate: allowPrivate, guard: ssrf.New(ssrf.WithAnyPort())}
	return integrations.Provider{Manifest: adapter.Manifest(), Connection: adapter, WarehouseFeed: adapter}
}

func (a *Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "ClickHouse", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryDatabase()},
		Capabilities:     []v1.Capability{v1.Capability_CAPABILITY_WAREHOUSE_FEED},
		Description:      "Keep a copy of your events, contacts and orders in your ClickHouse, for your own queries and reports.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/clickhouse",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a database", Body: "Run CREATE DATABASE feed; and use it for nothing else. It needs ClickHouse " + oldestServer.String() + " or later and the engine Atomic or Shared, which a new database has."},
			{Title: "Create a user for the feed", Body: "Run CREATE USER feed IDENTIFIED BY '…'; GRANT " + strings.Join(append(rightsNeeded(), rightToUpdate), ", ") + " ON feed.* TO feed;"},
			{Title: "Let others read", Body: "Run GRANT SELECT ON feed.* TO analyst; for each user who reads the data. A view reads its table with the rights of the reader."},
			{Title: "Allow the connection", Body: "Let the server that runs this app through the database's firewall, to the HTTPS port. If your server signs its certificate itself, paste its CA certificate."},
		},
		AccountSchemaJson: accountSchema,
	}
}

const accountSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["host","port","database","username","password"],"x-identity":["host","port","database"],"properties":{` +
	`"host":{"type":"string","title":"Host","description":"The server's name or IP address only, such as clickhouse.example.com.","minLength":1,"maxLength":253},` +
	`"port":{"type":"string","title":"Port","description":"The port of the HTTPS interface, usually 8443.","default":"8443","pattern":"^[1-9][0-9]{0,4}$"},` +
	`"database":{"type":"string","title":"Database","description":"The name of a database that is used for nothing else.","minLength":1,"maxLength":128},` +
	`"username":{"type":"string","title":"Username","description":"A user with the rights listed in the guide on that database.","minLength":1,"maxLength":255},` +
	`"password":{"type":"string","title":"Password","description":"The password of that database user.","minLength":1,"maxLength":1000,"writeOnly":true},` +
	`"caCertificate":{"type":"string","title":"CA certificate","description":"The PEM certificate of the authority that signed the server's own. Leave it blank if the certificate is publicly trusted.","maxLength":16384}}}`

type account struct {
	host, database, user, password, certificate string
	port                                        uint16
}

// accountOf reads the settings. With one that cannot name a database it returns the setting's name.
func accountOf(credentials map[string]string) (to account, wrong string) {
	to = account{
		database: credentials[databaseSetting], user: credentials[userSetting], password: credentials[passwordSetting],
		certificate: credentials[certificateSetting],
	}
	var ok bool
	if to.host, ok = databaseaccess.Host(credentials[hostSetting]); !ok {
		return account{}, hostSetting
	}
	port, err := strconv.ParseUint(cmp.Or(credentials[portSetting], defaultPort), 10, 16)
	if err != nil || port == 0 {
		return account{}, portSetting
	}
	to.port = uint16(port)
	for _, name := range []string{databaseSetting, userSetting, passwordSetting} {
		// The user and the password are sent as headers, which hold no control characters.
		if value := credentials[name]; value == "" || strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return account{}, name
		}
	}
	if len(to.id()) > maxAccountID {
		return account{}, databaseSetting
	}
	return to, ""
}

func (a account) address() string { return net.JoinHostPort(a.host, strconv.Itoa(int(a.port))) }

// id names the database, and stays the same when its user or password is replaced.
func (a account) id() string { return a.address() + "/" + a.database }
