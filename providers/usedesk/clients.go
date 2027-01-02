package usedesk

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"github.com/getsphericon/integrations/internal/exchange"
	"github.com/getsphericon/integrations/internal/phonenumber"
	"github.com/samber/lo"
)

// pageSize is what Usedesk returns of a list at most. An offset counts pages, not records.
const pageSize = 100

// namesOf splits the one name Usedesk keeps at its first space.
func namesOf(name string) (first, last string) {
	first, last, _ = strings.Cut(strings.TrimSpace(name), " ")
	return first, strings.TrimSpace(last)
}

// listedClient is a client of the list, which gives one address and one number.
type listedClient struct {
	ID    json.Number
	Name  string
	Email string `json:"emails"`
	Phone string
}

// client is one client read by its id.
type client struct {
	ID        json.Number
	Name      string
	CompanyID json.Number `json:"company_id"`
	Spammer   json.Number
	Emails    []struct{ Email string }
	Phones    []struct{ Phone string }
	Addresses []struct{ Country, City string }
}

// spam says whether an agent marked the client as a spammer.
func (c client) spam() bool {
	flag, err := c.Spammer.Int64()
	return err == nil && flag != 0
}

func (c client) email() string {
	for _, row := range c.Emails {
		if email := strings.TrimSpace(row.Email); email != "" {
			return email
		}
	}
	return ""
}

// phone is the first number whose country is known, or the first one when none is.
func (c client) phone() string {
	numbers := lo.Map(c.Phones, func(row struct{ Phone string }, _ int) string { return strings.TrimSpace(row.Phone) })
	return phonenumber.PickRegional(numbers...)
}

// place is the city and the country of the first address that names either. Both are of one address, so
// that a city never stands in the country of another.
func (c client) place() (city, country string) {
	for _, row := range c.Addresses {
		city, country = strings.TrimSpace(row.City), countryOf(row.Country)
		if city != "" || country != "" {
			return city, country
		}
	}
	return "", ""
}

// client reads one client. Usedesk answers with a list of one.
func (a *Adapter) client(ctx context.Context, credentials map[string]string, id string) (client, exchange.Answer, error) {
	var found []struct{ Client client }
	answer, err := a.call(ctx, credentials, "client", map[string]string{"client_id": id}, &found)
	if err != nil || answer.Issue != nil {
		return client{}, answer, err
	}
	if len(found) != 1 || idOf(found[0].Client.ID) != id {
		return client{}, answer, errResponse
	}
	return found[0].Client, answer, nil
}

// bound holds a listed client to the connected account: the list does not tell whose its clients are, and the
// secret key can be replaced by one of another account.
func (a *Adapter) bound(ctx context.Context, account *v1.Account, listed listedClient) (*v1.Issue, error) {
	id := idOf(listed.ID)
	if id == "" {
		return nil, errResponse
	}
	found, answer, err := a.client(ctx, account.GetCredentials().GetValues(), id)
	if err != nil || answer.Issue != nil {
		return answer.Issue, err
	}
	if idOf(found.CompanyID) != account.GetId() {
		return &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_INVALID_CREDENTIALS}, nil
	}
	return nil, nil
}

// position is where an import goes on: the next page, and the first client of the page before it, which
// tells a list that does not move on.
type position struct {
	Page  int    `json:"p"`
	First string `json:"f"`
}

// ReadImportPage reads one page of the clients. Usedesk filters them by the time of their creation alone,
// so no changes of a period are read.
func (a *Adapter) ReadImportPage(ctx context.Context, req *v1.ReadImportPageRequest) (*v1.ReadImportPageResponse, error) {
	unsupported := &v1.ReadImportPageResponse{Issue: &v1.Issue{Kind: v1.IssueKind_ISSUE_KIND_UNSUPPORTED}}
	if req.GetStreamId() != clientsStream {
		return unsupported, nil
	}
	var at position
	if checkpoint := req.GetCheckpoint(); len(checkpoint) != 0 && (json.Unmarshal(checkpoint, &at) != nil || at.Page <= 0) {
		return unsupported, nil
	}
	var rows []listedClient
	answer, err := a.call(ctx, req.GetAccount().GetCredentials().GetValues(), "clients", map[string]string{"offset": strconv.Itoa(at.Page)}, &rows)
	if err != nil || answer.Issue != nil {
		return &v1.ReadImportPageResponse{Issue: answer.Issue}, err
	}
	if len(rows) > 0 {
		issue, err := a.bound(ctx, req.GetAccount(), rows[0])
		if err != nil || issue != nil {
			return &v1.ReadImportPageResponse{Issue: issue}, err
		}
	}
	out := &v1.ReadImportPageResponse{Complete: len(rows) < pageSize}
	for _, row := range rows {
		id := idOf(row.ID)
		if id == "" {
			return nil, errResponse
		}
		email, phone := strings.TrimSpace(row.Email), phonenumber.PickRegional(strings.TrimSpace(row.Phone))
		if email == "" && phone == "" {
			out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Skipped{Skipped: &v1.SkippedRecord{
				ExternalId: id, Reason: v1.SkippedRecordReason_SKIPPED_RECORD_REASON_INVALID,
			}}})
			continue
		}
		first, last := namesOf(row.Name)
		out.Operations = append(out.Operations, &v1.ImportOperation{Effect: &v1.ImportOperation_Customer{Customer: &v1.Customer{
			ExternalId: id, Email: email, Phone: phone, FirstName: first, LastName: last,
		}}})
	}
	if out.Complete {
		return out, nil
	}
	next := position{Page: at.Page + 1, First: idOf(rows[0].ID)}
	if next.First == at.First {
		return nil, errResponse
	}
	if out.Checkpoint, err = json.Marshal(next); err != nil {
		return nil, errResponse
	}
	return out, nil
}
