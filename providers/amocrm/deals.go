package amocrm

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	tokenParameter = "token"

	// The kinds of a reference: a deal that was added, and one whose stage changed.
	createdKind = "created"
	statusKind  = "status"

	// The stages every pipeline ends in.
	wonStatus  = 142
	lostStatus = 143

	maxReferences = 100
)

// moveFacts are what a webhook says of a move, kept in the reference: a read made later would see the
// deal as it has become. They hold no personal data.
type moveFacts struct {
	Status   int64 `json:"s"`
	Pipeline int64 `json:"l"`
	At       int64 `json:"t"`
}

var (
	webhookEvents = []string{"add_lead", "status_lead"}

	// leadKey names the id of a deal in a webhook's form.
	leadKey = regexp.MustCompile(`^leads\[(add|status)\]\[([0-9]{1,4})\]\[id\]$`)
)

type webhook struct {
	Destination string
	Disabled    bool
	Settings    []string
}

// split is an address's place, its host and path, and its token.
func split(address string) (place, token string) {
	parsed, err := url.Parse(address)
	if err != nil {
		return address, ""
	}
	host := strings.ToLower(parsed.Hostname())
	if port := parsed.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	return host + strings.TrimSuffix(parsed.EscapedPath(), "/"), parsed.Query().Get(tokenParameter)
}

// SetTopicSubscription keeps one webhook at the address, with a secret token, or removes every webhook
// of the address. The token is the one an earlier answer returned, or a new one.
func (a *Adapter) SetTopicSubscription(ctx context.Context, req *v1.TopicSubscriptionRequest) (*v1.TopicSubscriptionResponse, error) {
	answer := func(issue v1.CheckIssue) (*v1.TopicSubscriptionResponse, error) {
		return &v1.TopicSubscriptionResponse{Issue: issue}, nil
	}
	address, err := url.Parse(req.GetUrl())
	if req.GetTopicId() != dealsTopic || err != nil {
		return answer(v1.CheckIssue_CHECK_ISSUE_UNSUPPORTED)
	}
	acc, _, issue, err := a.bound(ctx, req.GetCredentials(), req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.TopicSubscriptionResponse{Issue: issue}, err
	}
	var list struct {
		Embedded struct{ Webhooks []webhook } `json:"_embedded"`
	}
	status, err := a.call(ctx, acc, http.MethodGet, "/api/v4/webhooks", nil, &list)
	if err != nil {
		return nil, err
	}
	if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return answer(issue)
	}
	response := &v1.TopicSubscriptionResponse{}
	var wanted string
	if req.GetActive() {
		secret := req.GetVerificationSettings()[webhookToken]
		if secret == "" {
			secret = rand.Text()
		}
		// The token comes beside an issue too, for a webhook that carries it may have been made.
		response.VerificationSettings = map[string]string{webhookToken: secret}
		query := address.Query()
		query.Set(tokenParameter, secret)
		address.RawQuery = query.Encode()
		wanted = address.String()
	}
	present := false
	var stale []string
	secret := response.GetVerificationSettings()[webhookToken]
	off := ""
	for _, hook := range list.Embedded.Webhooks {
		// amoCRM may give an address back written another way, so it is compared by its parts.
		place, token := split(hook.Destination)
		if here, _ := split(req.GetUrl()); place != here {
			continue
		}
		ours := secret != "" && token == secret
		whole := !hook.Disabled && !slices.ContainsFunc(webhookEvents, func(event string) bool { return !slices.Contains(hook.Settings, event) })
		if ours && whole {
			present = true
			continue
		}
		if ours {
			off = hook.Destination
		}
		stale = append(stale, hook.Destination)
	}
	remove := func(destination string) (v1.CheckIssue, error) {
		status, err := a.call(ctx, acc, http.MethodDelete, "/api/v4/webhooks", map[string]string{"destination": destination}, nil)
		if err != nil || status == http.StatusNotFound {
			return v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, err
		}
		return statusIssue(status), nil
	}
	// A failed write is answered with an issue, as the token beside it must be kept.
	failed := func(issue v1.CheckIssue, err error) bool {
		if err != nil {
			issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
		}
		response.Issue = issue
		return issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED
	}
	// A webhook with the token that was turned off is removed first, so that it starts anew.
	if at := slices.Index(stale, off); off != "" && at >= 0 {
		if failed(remove(off)) {
			return response, nil
		}
		stale = slices.Delete(stale, at, at+1)
	}
	if req.GetActive() && !present {
		status, err := a.call(ctx, acc, http.MethodPost, "/api/v4/webhooks", map[string]any{"destination": wanted, "settings": webhookEvents}, nil)
		if err != nil {
			response.Issue = v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE
			return response, nil
		}
		if status == http.StatusBadRequest || status == http.StatusUnprocessableEntity {
			response.Issue = v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED
			return response, nil
		}
		if status != http.StatusCreated && status != http.StatusOK {
			response.Issue = cmp.Or(statusIssue(status), v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE)
			return response, nil
		}
	}
	// The ones it replaces go last, so that no change of a deal falls between the two.
	for _, destination := range stale {
		if failed(remove(destination)) {
			return response, nil
		}
	}
	return response, nil
}

func outcome(o v1.CallbackOutcome) *v1.VerifyCallbackResponse {
	return &v1.VerifyCallbackResponse{Outcome: o}
}

// VerifyCallback checks the token of the address and names the deals. amoCRM signs nothing, so only
// their ids are trusted, and each deal is read from the account.
func (a *Adapter) VerifyCallback(ctx context.Context, req *v1.VerifyCallbackRequest) (*v1.VerifyCallbackResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	secret := req.GetSettings()[webhookToken]
	address, err := url.Parse(req.GetUrl())
	if secret == "" || err != nil || subtle.ConstantTimeCompare([]byte(address.Query().Get(tokenParameter)), []byte(secret)) != 1 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNAUTHENTIC), nil
	}
	form, err := url.ParseQuery(string(req.GetBody()))
	if req.GetMethod() != http.MethodPost || err != nil || len(form) == 0 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	var keys []string
	for key := range form {
		if leadKey.MatchString(key) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_UNSUPPORTED), nil
	}
	if len(keys) > maxReferences {
		return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
	}
	slices.Sort(keys)
	var references []*v1.NotificationReference
	for _, key := range keys {
		parts := leadKey.FindStringSubmatch(key)
		id, err := strconv.ParseInt(form.Get(key), 10, 64)
		if err != nil || id <= 0 {
			return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
		}
		kind, delivery := createdKind, fmt.Sprintf("%d:%s", id, createdKind)
		var facts []byte
		if parts[1] == statusKind {
			number := func(name string) int64 {
				value, _ := strconv.ParseInt(form.Get("leads[status]["+parts[2]+"]["+name+"]"), 10, 64)
				return value
			}
			move := moveFacts{Status: number("status_id"), Pipeline: number("pipeline_id"), At: number("last_modified")}
			if move.Status <= 0 || move.Pipeline <= 0 || move.At <= 0 {
				return outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_MALFORMED), nil
			}
			if facts, err = json.Marshal(move); err != nil {
				return nil, errResponse
			}
			kind, delivery = statusKind, fmt.Sprintf("%d:%s:%d:%d:%d", id, statusKind, move.Pipeline, move.Status, move.At)
		}
		references = append(references, &v1.NotificationReference{Kind: kind, Id: strconv.FormatInt(id, 10), DeliveryId: delivery, Facts: facts})
	}
	reply := outcome(v1.CallbackOutcome_CALLBACK_OUTCOME_VERIFIED)
	reply.Result = &v1.VerifyCallbackResponse_BusinessEvents{BusinessEvents: &v1.BusinessEvents{NotificationReferences: references}}
	reply.Acknowledgement = &v1.CallbackChallenge{StatusCode: http.StatusOK}
	return reply, nil
}

type lead struct {
	ID         int64
	Price      *float64
	StatusID   int64 `json:"status_id"`
	PipelineID int64 `json:"pipeline_id"`
	CreatedAt  int64 `json:"created_at"`
	IsDeleted  bool  `json:"is_deleted"`
	Embedded   struct {
		Contacts []struct {
			ID     int64
			IsMain bool `json:"is_main"`
		}
	} `json:"_embedded"`
}

// contactID is the deal's main contact, or its only one.
func (l lead) contactID() int64 {
	for _, contact := range l.Embedded.Contacts {
		if contact.IsMain {
			return contact.ID
		}
	}
	if len(l.Embedded.Contacts) == 1 {
		return l.Embedded.Contacts[0].ID
	}
	return 0
}

// change is what a move of a deal is recorded as.
func (m moveFacts) change(id int64) (action, message string) {
	switch m.Status {
	case wonStatus:
		return "Deal Won", fmt.Sprintf("%d:won:%d", id, m.At)
	case lostStatus:
		return "Deal Lost", fmt.Sprintf("%d:lost:%d", id, m.At)
	default:
		return "Deal Stage Changed", fmt.Sprintf("%d:%d:%d:%d", id, m.Pipeline, m.Status, m.At)
	}
}

func ignored(reason v1.NotificationIgnoreReason) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Ignored{Ignored: reason}}
}

func operations(items ...*v1.EventSourceResult) *v1.ResolveNotificationResponse {
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{Items: items}}}
}

func skip(reason string) *v1.ResolveNotificationResponse {
	return operations(&v1.EventSourceResult{Operation: &v1.EventSourceResult_Ignore{Ignore: &v1.EventSourceIgnore{Reason: reason}}})
}

// read reads one record. The answer is set when there is nothing to go on with.
func (a *Adapter) read(ctx context.Context, acc account, path string, output any) (*v1.ResolveNotificationResponse, error) {
	status, err := a.call(ctx, acc, http.MethodGet, path, nil, output)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusOK:
		return nil, nil
	// amoCRM answers 204 for a record that does not exist.
	case status == http.StatusNoContent || status == http.StatusNotFound:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	// The account was read just before, so this is the user's rights and not a blocked address.
	case status == http.StatusForbidden:
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_ACCESS_DENIED), nil
	default:
		return &v1.ResolveNotificationResponse{Issue: cmp.Or(statusIssue(status), v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE)}, nil
	}
}

// ResolveNotification reads the deal, its main contact and the names of its stage and pipeline. The
// person is named by email alone: an id of amoCRM's could be taken for one of the caller's own.
func (a *Adapter) ResolveNotification(ctx context.Context, req *v1.ResolveNotificationRequest) (*v1.ResolveNotificationResponse, error) {
	reference := req.GetReference()
	kind := reference.GetKind()
	id, err := strconv.ParseInt(reference.GetId(), 10, 64)
	var move moveFacts
	if (kind != createdKind && kind != statusKind) || err != nil || id <= 0 ||
		kind == statusKind && (json.Unmarshal(reference.GetFacts(), &move) != nil || move.Status <= 0 || move.At <= 0) {
		return nil, errResponse
	}
	acc, info, issue, err := a.bound(ctx, req.GetCredentials(), req.GetAccountId())
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return &v1.ResolveNotificationResponse{Issue: issue}, err
	}
	var deal lead
	if stop, err := a.read(ctx, acc, "/api/v4/leads/"+reference.GetId()+"?with=contacts", &deal); stop != nil || err != nil {
		return stop, err
	}
	if deal.ID != id {
		return nil, errResponse
	}
	if deal.IsDeleted {
		return ignored(v1.NotificationIgnoreReason_NOTIFICATION_IGNORE_REASON_NOT_FOUND), nil
	}
	// A deal that has moved on is recorded by the event of its later move.
	if kind == statusKind && (deal.StatusID != move.Status || deal.PipelineID != move.Pipeline) {
		return skip("the deal has left that stage"), nil
	}
	person := deal.contactID()
	if person <= 0 {
		return skip("the deal has no main contact"), nil
	}
	var row contact
	if stop, err := a.read(ctx, acc, "/api/v4/contacts/"+strconv.FormatInt(person, 10), &row); stop != nil || err != nil {
		return stop, err
	}
	email := row.email()
	if email == "" {
		return skip("the deal's contact has no email address"), nil
	}
	action, message, at := "Deal Created", fmt.Sprintf("%d:created", deal.ID), deal.CreatedAt
	if kind == statusKind {
		action, message = move.change(deal.ID)
		at = move.At
	}
	if at <= 0 {
		return nil, errResponse
	}
	properties := map[string]any{"dealId": reference.GetId()}
	if deal.Price != nil {
		properties["value"] = *deal.Price
	}
	if info.Currency != "" {
		properties["currency"] = info.Currency
	}
	var pipeline struct {
		Name     string
		Embedded struct {
			Statuses []struct {
				ID   int64
				Name string
			}
		} `json:"_embedded"`
	}
	stop, err := a.read(ctx, acc, "/api/v4/leads/pipelines/"+strconv.FormatInt(deal.PipelineID, 10), &pipeline)
	if err != nil {
		return nil, err
	}
	// A pipeline that is gone or out of sight leaves the deal without its names; a failure waits.
	if stop.GetIssue() != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return stop, nil
	}
	if pipeline.Name != "" {
		properties["pipeline"] = pipeline.Name
	}
	for _, stage := range pipeline.Embedded.Statuses {
		if stage.ID == deal.StatusID && stage.Name != "" {
			properties["stage"] = stage.Name
		}
	}
	traits := map[string]string{"email": email}
	first, last := row.names()
	for name, value := range map[string]string{"firstName": first, "lastName": last} {
		if value != "" {
			traits[name] = value
		}
	}
	claim, claimErr := json.Marshal(traits)
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, errResponse
	}
	occurred := timestamppb.New(time.Unix(at, 0).UTC())
	return operations(
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: message, OccurredAt: occurred,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		&v1.EventSourceResult{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: message, OccurredAt: occurred,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
		},
	), nil
}
