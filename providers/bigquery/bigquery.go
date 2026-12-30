// Package bigquery keeps a Warehouse feed in a BigQuery dataset of the customer's own.
package bigquery

import (
	"crypto/rsa"
	_ "embed"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/golang-jwt/jwt/v5"
)

//go:embed bigquery.png
var logo string

const (
	ID              = "bigquery"
	SettingsVersion = 1

	projectSetting  = "project"
	datasetSetting  = "dataset"
	locationSetting = "location"
	keySetting      = "serviceAccountKey"
)

type Adapter struct {
	service *exchange.Service
}

func New(client *http.Client) integrations.Provider {
	adapter := &Adapter{service: exchange.New(client)}
	return integrations.Provider{Manifest: adapter.Manifest(), Connection: adapter, WarehouseFeed: adapter}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "BigQuery", SettingsVersion: SettingsVersion, SettingsVersionsRead: []uint32{SettingsVersion},
		Maturity:         v1.Maturity_MATURITY_BETA,
		Categories:       []*v1.Category{integrations.CategoryDatabase()},
		Capabilities:     []v1.Capability{v1.Capability_CAPABILITY_WAREHOUSE_FEED},
		Description:      "Keep a copy of your events, contacts and orders in your BigQuery, for your own queries and reports.",
		DocumentationUrl: "https://getsphericon.com/docs/integrations/bigquery",
		SetupSections: []*v1.SetupSection{
			{Title: "Create a dataset", Body: "In a Google Cloud project with billing, enable the BigQuery API and create a dataset that is used for nothing else. Set its time travel window to 2 days, so that what is deleted here is gone sooner there, and no expiration of its tables."},
			{Title: "Create a service account", Body: "Give it two roles: BigQuery Job User (" + jobUserRole + ") on the project, and BigQuery Data Editor (" + dataEditorRole + ") on the dataset alone. Then download a JSON key of it. A new organization may forbid such keys until its administrator allows them."},
			{Title: "Let others read", Body: "Give whoever reads the data the role BigQuery Data Viewer on the dataset. Put no row access policy, policy tag or data mask on the feed's tables: the feed refuses to load into such a table. Show those readers views in another dataset instead."},
			{Title: "Know what it costs", Body: "Google bills your project for what the feed's queries read and for the storage. The guide says how much that is, and a longer interval makes it less."},
		},
		AccountSchemaJson: accountSchema,
	}
}

const accountSchema = `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","additionalProperties":false,"required":["project","dataset","location","serviceAccountKey"],"x-identity":["project","dataset"],"properties":{` +
	`"project":{"type":"string","title":"Project ID","description":"The ID of the Google Cloud project that holds the dataset, such as example-project. Not its name or number.","pattern":"^([a-z0-9.-]+:)?[a-z][a-z0-9-]{4,28}[a-z0-9]$","maxLength":100},` +
	`"dataset":{"type":"string","title":"Dataset","description":"The name of a dataset that is used for nothing else.","pattern":"^[A-Za-z0-9_]+$","minLength":1,"maxLength":150},` +
	`"location":{"type":"string","title":"Data location","description":"Where the dataset is, as its details show it, such as EU, US or europe-west1.","pattern":"^[A-Za-z][A-Za-z0-9-]*$","maxLength":50},` +
	`"serviceAccountKey":{"type":"string","title":"Service account key","description":"The whole text of the JSON key file of the service account, from Google Cloud, IAM, Service accounts, Keys.","minLength":1,"maxLength":16384,"writeOnly":true}}}`

var (
	projectID    = regexp.MustCompile(`^([a-z0-9.-]+:)?[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	datasetName  = regexp.MustCompile(`^[A-Za-z0-9_]{1,150}$`)
	locationName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,49}$`)
)

type account struct {
	project, dataset, location string
	email, keyID               string
	key                        *rsa.PrivateKey
}

// accountOf reads the settings. With one that cannot be used it returns the setting's name.
func accountOf(credentials map[string]string) (to account, wrong string) {
	to = account{project: credentials[projectSetting], dataset: credentials[datasetSetting], location: credentials[locationSetting]}
	switch {
	case !projectID.MatchString(to.project) || len(to.project) > 100:
		return account{}, projectSetting
	case !datasetName.MatchString(to.dataset):
		return account{}, datasetSetting
	case !locationName.MatchString(to.location):
		return account{}, locationSetting
	}
	// Nothing else of a key file is read.
	var file struct {
		Type         string `json:"type"`
		ClientEmail  string `json:"client_email"`
		PrivateKey   string `json:"private_key"`
		PrivateKeyID string `json:"private_key_id"`
	}
	if json.Unmarshal([]byte(credentials[keySetting]), &file) != nil || file.Type != "service_account" ||
		!strings.Contains(file.ClientEmail, "@") || file.PrivateKeyID == "" {
		return account{}, keySetting
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(file.PrivateKey))
	if err != nil {
		return account{}, keySetting
	}
	to.email, to.keyID, to.key = file.ClientEmail, file.PrivateKeyID, key
	return to, ""
}

// id names the dataset, and stays the same when its key is replaced.
func (a account) id() string { return a.project + "." + a.dataset }
