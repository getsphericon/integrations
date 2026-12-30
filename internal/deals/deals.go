// Package deals fills the typed facts of a deal alike for every CRM.
package deals

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var (
	decimal  = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
	currency = regexp.MustCompile(`^[A-Z]{3}$`)
)

// Won is the winning of a deal. An amount or a currency that the CRM does not give, or that is none, is left empty.
func Won(id string, at time.Time, amount, code string) *v1.EventSourceTrack_DealWon {
	won := &v1.DealWon{ExternalId: id, WonAt: timestamppb.New(at)}
	if decimal.MatchString(amount) && strings.Trim(amount, "0.") != "" {
		won.Amount = amount
	}
	if currency.MatchString(code) {
		won.Currency = code
	}
	return &v1.EventSourceTrack_DealWon{DealWon: won}
}

// Left is a deal that is not won any more.
func Left(id string, at time.Time) *v1.EventSourceTrack_DealLeftWon {
	return &v1.EventSourceTrack_DealLeftWon{DealLeftWon: &v1.DealLeftWon{ExternalId: id, LeftAt: timestamppb.New(at)}}
}

// Leaving is a change by which a deal left Won, reported about nobody.
type Leaving struct {
	DealID, Action, MessageID string
	// At is when the change was made, and Left when the deal left Won.
	At, Left time.Time
}

// OrNobody is reply, or the leaving alone when reply records nothing: a deal whose person cannot be told is still
// not won any more. An issue stays, since a later read may tell more.
func (l Leaving) OrNobody(reply *v1.ResolveNotificationResponse) *v1.ResolveNotificationResponse {
	if reply.GetIssue() != nil {
		return reply
	}
	for _, item := range reply.GetOperations().GetItems() {
		if item.GetTrack() != nil {
			return reply
		}
	}
	// A map of strings always marshals.
	properties, _ := json.Marshal(map[string]string{"dealId": l.DealID})
	return &v1.ResolveNotificationResponse{Result: &v1.ResolveNotificationResponse_Operations{Operations: &v1.NotificationOperations{
		Items: []*v1.EventSourceResult{{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: l.MessageID, OccurredAt: timestamppb.New(l.At),
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{
				Action: l.Action, PropertiesJson: properties, Deal: Left(l.DealID, l.Left),
			}},
		}},
	}}}
}
