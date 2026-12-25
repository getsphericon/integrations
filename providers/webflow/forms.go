package webflow

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

const (
	pageSize     = 100
	maxFormPages = 10
)

// fields are the types of a form's fields, by name.
type fields map[string]string

// UnmarshalJSON reads the fields by their ids, as an object or as the list of objects Webflow's
// example of the list of forms shows.
func (f *fields) UnmarshalJSON(data []byte) error {
	type field struct {
		DisplayName string
		Type        string
	}
	var all []map[string]field
	var one map[string]field
	if json.Unmarshal(data, &one) == nil {
		all = []map[string]field{one}
	} else if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	*f = fields{}
	for _, byID := range all {
		for _, item := range byID {
			// Of two fields of one name a submission holds one value, so an Email field counts.
			if (*f)[item.DisplayName] != "Email" {
				(*f)[item.DisplayName] = item.Type
			}
		}
	}
	return nil
}

type form struct {
	ID          string
	Element     string `json:"formElementId"`
	DisplayName string
	Fields      fields
}

// forms reads every form of the site.
func (a *Adapter) forms(ctx context.Context, token, site string) ([]form, v1.CheckIssue, error) {
	var all []form
	for page := range maxFormPages {
		var list struct {
			Forms      []form
			Pagination struct{ Total int }
		}
		_, issue, err := a.site(ctx, token, site, http.MethodGet,
			"/forms?limit="+strconv.Itoa(pageSize)+"&offset="+strconv.Itoa(page*pageSize), nil, &list)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		for _, item := range list.Forms {
			if !objectID.MatchString(item.ID) {
				return nil, 0, errResponse
			}
			all = append(all, item)
		}
		if len(list.Forms) == 0 || (page+1)*pageSize >= list.Pagination.Total {
			break
		}
	}
	slices.SortFunc(all, func(a, b form) int { return strings.Compare(a.ID, b.ID) })
	return all, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}
