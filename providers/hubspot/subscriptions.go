package hubspot

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	subscribed   = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_SUBSCRIBED
	unsubscribed = v1.EmailSubscriptionState_EMAIL_SUBSCRIPTION_STATE_UNSUBSCRIBED

	// statusInterval paces the reads of one contact's status each: HubSpot allows an account's
	// smallest plan 100 requests in 10 seconds.
	statusInterval = 125 * time.Millisecond
)

type subscriptionStatus struct {
	SubscriptionID int64
	Status         string
	LegalBasis     string
	Timestamp      time.Time
}

// subscriptions is what HubSpot records of each contact's email marketing, nil where it records
// neither answer. An opt-out of all email is a property of the contact. Who subscribed is read one
// contact at a time, for the subscription type named: reading them in batches takes the Enterprise
// plan.
func (a *Adapter) subscriptions(ctx context.Context, key, typeName string, contacts []contact) ([]*v1.EmailSubscription, v1.CheckIssue, error) {
	out := make([]*v1.EmailSubscription, len(contacts))
	var typeID int64
	if typeName != "" {
		id, issue, err := a.subscriptionTypeID(ctx, key, typeName)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		typeID = id
	}
	pace := time.NewTicker(statusInterval)
	defer pace.Stop()
	for i, row := range contacts {
		email := row.text("email")
		if email == "" {
			continue
		}
		if row.text(optOutProperty) == "true" {
			out[i] = &v1.EmailSubscription{State: unsubscribed, RecordedAt: row.optedOutAt()}
			continue
		}
		if typeName == "" {
			continue
		}
		select {
		case <-ctx.Done():
			return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, ctx.Err()
		case <-pace.C:
		}
		subscription, issue, err := a.subscription(ctx, key, email, typeID)
		if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
			return nil, issue, err
		}
		out[i] = subscription
	}
	return out, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// optedOutAt is when the opt-out that stands was set, nil when the history does not say.
func (c contact) optedOutAt() *timestamppb.Timestamp {
	var at time.Time
	for _, version := range c.PropertiesWithHistory[optOutProperty] {
		if version.Value == "true" && version.Timestamp.After(at) {
			at = version.Timestamp
		}
	}
	return recordedAt(at)
}

func recordedAt(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// subscriptionTypeID finds the active type of a name. A name that finds none, or several, is for a
// person to correct.
func (a *Adapter) subscriptionTypeID(ctx context.Context, key, name string) (int64, v1.CheckIssue, error) {
	var definitions struct {
		Results []struct {
			ID, Name string
			IsActive bool
		}
	}
	issue, err := a.read(ctx, key, http.MethodGet, "/communication-preferences/2026-09/definitions", nil, &definitions)
	if err != nil || issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return 0, issue, err
	}
	var found int64
	for _, definition := range definitions.Results {
		if !definition.IsActive || definition.Name != name {
			continue
		}
		id, err := strconv.ParseInt(definition.ID, 10, 64)
		if err != nil {
			return 0, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, errResponse
		}
		if found != 0 {
			return 0, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
		}
		found = id
	}
	if found == 0 {
		return 0, v1.CheckIssue_CHECK_ISSUE_SETUP_REQUIRED, nil
	}
	return found, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

func (a *Adapter) subscription(ctx context.Context, key, email string, typeID int64) (*v1.EmailSubscription, v1.CheckIssue, error) {
	var statuses struct{ Results []subscriptionStatus }
	path := "/communication-preferences/2026-09/statuses/" + url.PathEscape(email) + "?channel=EMAIL"
	status, err := a.call(ctx, key, http.MethodGet, path, nil, &statuses)
	if err != nil {
		return nil, v1.CheckIssue_CHECK_ISSUE_TEMPORARILY_UNAVAILABLE, err
	}
	// HubSpot has no status for an address it cannot read, which must not stop the other contacts.
	if status == http.StatusBadRequest || status == http.StatusNotFound {
		return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
	}
	if issue := statusIssue(status); issue != v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED {
		return nil, issue, nil
	}
	for _, record := range statuses.Results {
		if record.SubscriptionID != typeID {
			continue
		}
		switch {
		case record.Status == "UNSUBSCRIBED":
			return &v1.EmailSubscription{State: unsubscribed, RecordedAt: recordedAt(record.Timestamp)}, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		case record.Status == "SUBSCRIBED" && record.agreed():
			return &v1.EmailSubscription{State: subscribed, RecordedAt: recordedAt(record.Timestamp)}, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
		}
	}
	return nil, v1.CheckIssue_CHECK_ISSUE_UNSPECIFIED, nil
}

// agreed says whether HubSpot's SUBSCRIBED, "opted into the subscription type", is the person's own
// answer. On a legitimate interest or a contract it is the account's word and not theirs.
func (s subscriptionStatus) agreed() bool {
	switch s.LegalBasis {
	case "", "NON_GDPR", "CONSENT_WITH_NOTICE":
		return true
	default:
		return false
	}
}
