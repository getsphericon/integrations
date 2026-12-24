// Package meta implements WhatsApp template sending and webhooks through
// Meta's WhatsApp Business Cloud API.
package meta

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/getsphericon/integrations"
	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

//go:embed meta.png
var logo string

//go:embed schema/account.json
var accountSchema string

const (
	ID = "meta"
	// DefaultAPIURL is the Graph API version this adapter is written against.
	DefaultAPIURL = "https://graph.facebook.com/v23.0"
)

var phoneNumberID = regexp.MustCompile(`^[0-9]{1,32}$`)

type Adapter struct {
	client http.Client
	base   string
}

// New uses Meta's production Graph API unless a fixture endpoint is supplied.
func New(client *http.Client, baseURL string) *Adapter {
	if client == nil {
		client = http.DefaultClient
	}
	cfg := *client
	cfg.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if baseURL == "" {
		baseURL = DefaultAPIURL
	}
	return &Adapter{client: cfg, base: strings.TrimRight(baseURL, "/")}
}

func (*Adapter) Manifest() *v1.ProviderManifest {
	return &v1.ProviderManifest{
		LogoPng:    []byte(logo),
		ProviderId: ID, DisplayName: "WhatsApp (Meta Cloud API)", SettingsVersion: 1, SettingsVersionsRead: []uint32{1},
		Description:          "Send approved WhatsApp templates and receive delivery reports, replies and marketing preference changes through Meta's Cloud API.",
		DocumentationUrl:     "https://getsphericon.com/docs/integrations/whatsapp",
		Maturity:             v1.Maturity_MATURITY_BETA,
		Categories:           []*v1.Category{integrations.CategoryMessaging(), integrations.CategoryChat()},
		RequestHeaders:       []string{signatureHeader},
		Capabilities:         []v1.Capability{v1.Capability_CAPABILITY_WHATSAPP_SEND, v1.Capability_CAPABILITY_DELIVERY_CALLBACK},
		RequiredCapabilities: []v1.Capability{v1.Capability_CAPABILITY_WHATSAPP_SEND},
		AccountSchemaJson:    accountSchema,
	}
}

type account struct {
	token, phoneNumberID string
}

func accountOf(credentials map[string]string) (account, bool) {
	a := account{token: credentials["accessToken"], phoneNumberID: credentials["phoneNumberId"]}
	return a, a.token != "" && phoneNumberID.MatchString(a.phoneNumberID)
}

// apiError is the envelope Meta wraps every failure in. Only the numeric code is read.
type apiError struct {
	Error struct {
		Code *int `json:"code"`
	} `json:"error"`
}

// call performs one authorized request and returns the status and the bounded body.
// A non-nil error means no usable response arrived.
func (a *Adapter) call(ctx context.Context, acct account, method, endpoint string, payload []byte) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+acct.token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, nil, errors.New("provider transport failure")
	}
	defer func() { _ = resp.Body.Close() }()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return resp.StatusCode, nil, errors.New("cannot read provider response")
	}
	return resp.StatusCode, data, nil
}

// errorCode reads the code of an error envelope. Absent means the body carried none.
func errorCode(body []byte) (int, bool) {
	var e apiError
	if json.Unmarshal(body, &e) != nil || e.Error.Code == nil {
		return 0, false
	}
	return *e.Error.Code, true
}

type failure struct {
	diagnostic v1.Diagnostic
	kind       v1.FailureKind
}

// classify maps a Meta error code to its diagnostic and failure kind.
func classify(code int) (failure, bool) {
	switch code {
	case 190, 0:
		return failure{v1.Diagnostic_DIAGNOSTIC_UNAUTHORIZED, v1.FailureKind_FAILURE_KIND_AUTHENTICATION}, true
	case 10, 200, 131005, 131031, 368:
		return failure{v1.Diagnostic_DIAGNOSTIC_FORBIDDEN, v1.FailureKind_FAILURE_KIND_PERMISSION}, true
	case 130429, 131056:
		return failure{v1.Diagnostic_DIAGNOSTIC_THROTTLED, v1.FailureKind_FAILURE_KIND_THROTTLED}, true
	case 131049:
		return failure{v1.Diagnostic_DIAGNOSTIC_RECIPIENT_LIMITED, v1.FailureKind_FAILURE_KIND_THROTTLED}, true
	case 131050:
		return failure{v1.Diagnostic_DIAGNOSTIC_MARKETING_STOPPED, v1.FailureKind_FAILURE_KIND_OPTED_OUT}, true
	case 131026:
		return failure{v1.Diagnostic_DIAGNOSTIC_RECIPIENT_UNREACHABLE, v1.FailureKind_FAILURE_KIND_DESTINATION}, true
	case 130403:
		return failure{v1.Diagnostic_DIAGNOSTIC_PROVIDER_REFUSED, v1.FailureKind_FAILURE_KIND_DESTINATION}, true
	case 132001, 132015, 132016, 134102:
		return failure{v1.Diagnostic_DIAGNOSTIC_TEMPLATE_UNAVAILABLE, v1.FailureKind_FAILURE_KIND_CONTENT}, true
	case 132000, 132018, 131047, 131055, 134100, 100:
		return failure{v1.Diagnostic_DIAGNOSTIC_INVALID_MESSAGE, v1.FailureKind_FAILURE_KIND_CONTENT}, true
	default:
		return failure{}, false
	}
}

// failureKind is the kind a delivery failure code carries, ambiguous when Meta's code is unknown.
func failureKind(code int) v1.FailureKind {
	if f, ok := classify(code); ok {
		return f.kind
	}
	return v1.FailureKind_FAILURE_KIND_AMBIGUOUS
}
