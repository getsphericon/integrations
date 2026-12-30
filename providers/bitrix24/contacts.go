package bitrix24

import (
	"cmp"
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	// pageSize is what a list method returns at once.
	pageSize       = 50
	maxValueLength = 512
)

var notInName = regexp.MustCompile(`[^a-z0-9]+`)

// userField describes one of the account's own fields.
type userField struct {
	Type  string
	Label string `json:"listLabel"`
	Items []struct{ ID, VALUE string }
}

type multifield struct{ VALUE string }

type contact map[string]json.RawMessage

func (c contact) text(name string) string {
	var value string
	_ = json.Unmarshal(c[name], &value)
	return value
}

// values are the contact's addresses or numbers, in the order Bitrix24 keeps them.
func (c contact) values(name string) []string {
	var fields []multifield
	_ = json.Unmarshal(c[name], &fields)
	var values []string
	for _, field := range fields {
		if value := strings.TrimSpace(field.VALUE); value != "" {
			values = append(values, value)
		}
	}
	return values
}

// ReadImportPage reads the contacts in the order of their ids, going on from the last one read, so a
// contact that changes during the read hides no other. The checkpoint is that id.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	unsupported := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
	if req.GetStreamId() != contactsStream {
		return unsupported, nil
	}
	var after int64
	if checkpoint := string(req.GetCheckpoint()); checkpoint != "" {
		var err error
		if after, err = strconv.ParseInt(checkpoint, 10, 64); err != nil || after <= 0 {
			return unsupported, nil
		}
	}
	filter := map[string]any{">ID": after}
	if window := req.GetWindow(); window.GetUpdatedFrom() != "" || window.GetUpdatedUntil() != "" {
		from, fromErr := time.Parse(time.RFC3339Nano, window.GetUpdatedFrom())
		until, untilErr := time.Parse(time.RFC3339Nano, window.GetUpdatedUntil())
		if fromErr != nil || untilErr != nil || !from.Before(until) {
			return unsupported, nil
		}
		// Bitrix24 keeps whole seconds, so the period is widened to them.
		filter[">=DATE_MODIFY"] = from.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05-07:00")
		filter["<DATE_MODIFY"] = until.UTC().Add(time.Second - time.Nanosecond).Truncate(time.Second).Format("2006-01-02T15:04:05-07:00")
	}
	acc, ok := accountOf(req.GetAccount().GetCredentials().GetValues())
	if !ok || acc.host != req.GetAccount().GetId() {
		return &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}}, nil
	}
	var rows []contact
	// start -1 spares Bitrix24 the count of all matching contacts.
	said, err := a.call(ctx, acc, "crm.contact.list", map[string]any{
		"order": map[string]string{"ID": "ASC"}, "filter": filter, "start": -1,
		"select": []string{"ID", "NAME", "LAST_NAME", "EMAIL", "PHONE", "ASSIGNED_BY_ID", "SOURCE_ID", "TYPE_ID", "UF_*"},
	}, &rows)
	if err != nil || said.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: said.Issue}, err
	}
	// A null list is not an empty one.
	if rows == nil {
		return nil, errResponse
	}
	out := &v1.ReadImportPageResponse{Complete: len(rows) < pageSize}
	if len(rows) == 0 {
		return out, nil
	}
	var description map[string]userField
	said, err = a.call(ctx, acc, "crm.contact.fields", map[string]any{}, &description)
	if err != nil || said.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: said.Issue}, err
	}
	for _, row := range rows {
		id, err := strconv.ParseInt(row.text("ID"), 10, 64)
		// A list that does not move on would be read for ever.
		if err != nil || id <= after {
			return nil, errResponse
		}
		after = id
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: row.text("ID"), Email: cmp.Or(row.values("EMAIL")...), Phone: phonenumber.PickRegional(row.values("PHONE")...),
			FirstName: row.text("NAME"), LastName: row.text("LAST_NAME"), Properties: row.properties(description),
		}}})
	}
	if !out.Complete {
		out.Checkpoint = []byte(strconv.FormatInt(after, 10))
	}
	return out, nil
}

// properties are the owner, the source, the type and the account's own fields of the contact.
func (c contact) properties(description map[string]userField) map[string]*structpb.Value {
	properties := make(map[string]*structpb.Value)
	for name, field := range map[string]string{"owner_id": "ASSIGNED_BY_ID", "source": "SOURCE_ID", "type": "TYPE_ID"} {
		if value := c.text(field); value != "" && len(value) <= maxValueLength {
			properties["custom."+name] = structpb.NewStringValue(value)
		}
	}
	for code, raw := range c {
		field, known := description[code]
		if !strings.HasPrefix(code, "UF_") || !known {
			continue
		}
		if value := field.value(raw); value != nil {
			properties["custom."+fieldName(field.Label, code)] = value
		}
	}
	return properties
}

// fieldName is a field's label with the end of its code, as a code tells a person nothing and two
// fields may share a label.
func fieldName(label, code string) string {
	name := strings.Trim(notInName.ReplaceAllString(strings.ToLower(label), "_"), "_")
	name = strings.TrimRight(name[:min(len(name), 32)], "_")
	return cmp.Or(name, "field") + "_" + strings.ToLower(code[max(0, len(code)-6):])
}

// value reads a field of one value or several, naming the options of a list. Files are left out.
func (f userField) value(raw json.RawMessage) *structpb.Value {
	var decoded any
	if f.Type == "file" || json.Unmarshal(raw, &decoded) != nil {
		return nil
	}
	items := []any{decoded}
	if list, ok := decoded.([]any); ok {
		items = list
	}
	var texts []string
	for _, item := range items {
		var text string
		switch item := item.(type) {
		case string:
			text = item
		case float64:
			text = strconv.FormatFloat(item, 'f', -1, 64)
		case bool:
			// An empty field of several values comes as false, whatever its type.
			if f.Type == "boolean" {
				return structpb.NewBoolValue(item)
			}
		}
		if f.Type == "enumeration" {
			label := ""
			for _, option := range f.Items {
				if option.ID == text {
					label = option.VALUE
				}
			}
			text = label
		}
		if text != "" {
			texts = append(texts, text)
		}
	}
	joined := strings.Join(texts, ", ")
	if joined == "" || len(joined) > maxValueLength {
		return nil
	}
	switch f.Type {
	case "boolean":
		return structpb.NewBoolValue(joined == "1" || joined == "Y")
	case "integer", "double":
		if number, err := strconv.ParseFloat(joined, 64); err == nil {
			return structpb.NewNumberValue(number)
		}
	}
	return structpb.NewStringValue(joined)
}
