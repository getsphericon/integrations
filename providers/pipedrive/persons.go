package pipedrive

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"github.com/samber/lo"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	pageSize = 100
	// maxValueLength keeps a page with long texts in many fields within one answer of the executor. A
	// smaller page would not do: Pipedrive charges the company's daily budget by the page.
	maxValueLength = 512
	// consentField is a person's email marketing status, which only a company with Campaigns has.
	consentField = "marketing_status"
)

var notInName = regexp.MustCompile(`[^a-z0-9]+`)

type contactPoint struct {
	Value   string
	Primary bool
}

type person struct {
	ID              int64
	FirstName       string `json:"first_name"`
	LastName        string `json:"last_name"`
	OwnerID         int64  `json:"owner_id"`
	Emails, Phones  []contactPoint
	IsDeleted       bool   `json:"is_deleted"`
	MarketingStatus string `json:"marketing_status"`
	Labels          json.RawMessage
	CustomFields    map[string]json.RawMessage `json:"custom_fields"`
}

type nextPage struct {
	NextCursor string `json:"next_cursor"`
}

// list is a list that Pipedrive may write as null when it is empty, which is not the same as leaving it
// out of the answer.
type list[T any] []T

func (l *list[T]) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, (*[]T)(l)); err != nil {
		return err
	}
	if *l == nil {
		*l = list[T]{}
	}
	return nil
}

// values are the person's addresses or numbers, the primary one first.
func values(points []contactPoint) []string {
	var first, rest []string
	for _, point := range points {
		if point.Primary {
			first = append(first, point.Value)
		} else {
			rest = append(rest, point.Value)
		}
	}
	return append(first, rest...)
}

func (p person) email() string { return cmp.Or(values(p.Emails)...) }

func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	token := req.GetAccount().GetCredentials().GetValues()[tokenSetting]
	if token == "" {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	query := url.Values{"limit": {strconv.Itoa(pageSize)}, "include_option_labels": {"true"}, "include_labels": {"true"}}
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		if !changedIn(query, window) {
			return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}, nil
		}
	}
	cursor := string(req.GetCheckpoint())
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	names, issue, err := a.fieldNames(ctx, token)
	if err != nil || issue != nil {
		return &v1.ReadImportPageResponse{Issue: issue}, err
	}
	if _, ok := names[consentField]; ok {
		query.Set("include_fields", consentField)
	}
	page, answer, err := a.persons(ctx, token, query)
	// Pipedrive does not say how long a cursor lasts. A refused one would be refused for ever, so the
	// listing starts over.
	if err == nil && cursor != "" && (answer.Status == http.StatusBadRequest || answer.Status == http.StatusNotFound) {
		query.Del("cursor")
		page, answer, err = a.persons(ctx, token, query)
	}
	if err != nil {
		return nil, err
	}
	if answer.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: answer.Issue}, nil
	}
	next := page.AdditionalData.NextCursor
	if next != "" && next == string(req.GetCheckpoint()) {
		return nil, errResponse
	}
	out := &v1.ReadImportPageResponse{Checkpoint: []byte(next), Complete: next == ""}
	for _, row := range page.Data {
		if row.ID <= 0 {
			return nil, errResponse
		}
		if row.IsDeleted {
			continue
		}
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: strconv.FormatInt(row.ID, 10), Email: row.email(), Phone: phonenumber.Pick(values(row.Phones)...),
			FirstName: row.FirstName, LastName: row.LastName, Properties: row.fields(names), EmailSubscription: row.subscription(),
		}}})
	}
	return out, nil
}

type personPage struct {
	Data           list[person] `json:"data" exchange:"required"`
	AdditionalData nextPage     `json:"additional_data"`
}

func (a *Adapter) persons(ctx context.Context, token string, query url.Values) (page personPage, answer exchange.Answer, err error) {
	answer, err = a.call(ctx, token, http.MethodGet, "/api/v2/persons?"+query.Encode(), nil, &page)
	return page, answer, err
}

// changedIn bounds the read by the window's period. Pipedrive takes whole seconds, so the period is
// widened to them.
func changedIn(query url.Values, window *v1.ImportReadWindow) bool {
	from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
	until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
	if fromErr != nil || untilErr != nil || !from.Before(until) {
		return false
	}
	query.Set("updated_since", from.UTC().Truncate(time.Second).Format(time.RFC3339))
	query.Set("updated_until", until.UTC().Add(time.Second-time.Nanosecond).Truncate(time.Second).Format(time.RFC3339))
	query.Set("sort_by", "update_time")
	return true
}

// fieldNames is the name each custom field is imported by, by its code, and consentField when the
// company has it. A code is a hash of 40 characters, which tells a person nothing, and two fields may
// share a label, so the name is the label with the start of the code.
func (a *Adapter) fieldNames(ctx context.Context, token string) (map[string]string, *v1.Issue, error) {
	names := make(map[string]string)
	var cursor string
	for {
		query := url.Values{"limit": {"500"}}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var page struct {
			// Every company has the fields of Pipedrive's own, so the list is never empty.
			Data []struct {
				Name   string `json:"field_name"`
				Code   string `json:"field_code"`
				Custom bool   `json:"is_custom_field"`
			} `exchange:"required"`
			AdditionalData nextPage `json:"additional_data"`
		}
		answer, err := a.call(ctx, token, http.MethodGet, "/api/v2/personFields?"+query.Encode(), nil, &page)
		if err != nil || answer.Issue != nil {
			return nil, answer.Issue, err
		}
		for _, field := range page.Data {
			if field.Custom || field.Code == consentField {
				names[field.Code] = fieldName(field.Name, field.Code)
			}
		}
		next := page.AdditionalData.NextCursor
		if next == "" {
			return names, nil, nil
		}
		if next == cursor {
			return nil, &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_TEMPORARILY_UNAVAILABLE}, errResponse
		}
		cursor = next
	}
}

func fieldName(label, code string) string {
	name := strings.Trim(notInName.ReplaceAllString(strings.ToLower(label), "_"), "_")
	name = strings.TrimRight(name[:min(len(name), 32)], "_")
	return cmp.Or(name, "field") + "_" + code[:min(len(code), 6)]
}

func (p person) fields(names map[string]string) map[string]*structpb.Value {
	fields := make(map[string]*structpb.Value)
	if p.OwnerID > 0 {
		fields["custom.owner_id"] = structpb.NewStringValue(strconv.FormatInt(p.OwnerID, 10))
	}
	if labels := fieldValue(p.Labels); labels != nil {
		fields["custom.labels"] = labels
	}
	for code, raw := range p.CustomFields {
		name, known := names[code]
		if value := fieldValue(raw); known && value != nil {
			fields["custom."+name] = value
		}
	}
	return fields
}

// fieldValue reads a value of any type of field: a plain one, the label of an option, the value of an
// object such as an amount or an address, and several options joined by commas.
func fieldValue(raw json.RawMessage) *structpb.Value {
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		return nil
	}
	switch value := plain(decoded).(type) {
	case string:
		if value != "" && len(value) <= maxValueLength {
			return structpb.NewStringValue(value)
		}
	case float64:
		return structpb.NewNumberValue(value)
	case bool:
		return structpb.NewBoolValue(value)
	}
	return nil
}

func plain(value any) any {
	switch value := value.(type) {
	case map[string]any:
		if label, ok := value["label"].(string); ok {
			return label
		}
		if _, nested := value["value"].(map[string]any); nested {
			return nil
		}
		return plain(value["value"])
	case []any:
		labels := lo.FilterMap(value, func(item any, _ int) (string, bool) {
			label, ok := plain(item).(string)
			return label, ok && label != ""
		})
		return strings.Join(labels, ", ")
	default:
		return value
	}
}

// subscription is the person's marketing status. Pipedrive gives no time of it. "archived" is someone
// who was subscribed before, which is neither an agreement nor a refusal.
func (p person) subscription() *v1.EmailSubscription {
	switch {
	case p.email() == "":
		return nil
	case p.MarketingStatus == "subscribed":
		return &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED}
	case p.MarketingStatus == "unsubscribed":
		return &v1.EmailSubscription{State: v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED}
	default:
		return nil
	}
}
