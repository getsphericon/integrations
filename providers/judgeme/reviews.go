package judgeme

import (
	"cmp"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	action = "Review Submitted"
	// adminSource is the source of a review the store made in its admin.
	adminSource = "admin"

	maxEmail = 254
	maxName  = 200
)

// review is what is read of a review. Its title, text, pictures, address and the name its author
// typed are not.
type review struct {
	ID            int64  `json:"id"`
	Rating        int    `json:"rating"`
	Source        string `json:"source"`
	Imported      bool   `json:"imported"`
	VerifiedBuyer *bool  `json:"verified_buyer"`
	Product       int64  `json:"product_external_id"`
	ProductTitle  string `json:"product_title"`
	Created       string `json:"created_at"`
	Reviewer      struct {
		Email string `json:"email"`
	} `json:"reviewer"`
}

func messageID(id int64) string { return "review:" + strconv.FormatInt(id, 10) }

// notTheirs says why a review is not an act of its reviewer in this shop, if it is not.
func (r review) notTheirs() string {
	switch {
	case r.Imported:
		return "the review was imported into Judge.me"
	case r.Source == adminSource:
		return "the store made the review"
	}
	return ""
}

// events are the claim of who the reviewer is and what they did. A reason says why none can be made.
// They carry no consent: Judge.me records none that the reviewer gave the store.
func (r review) events() (events []*v1.EventSourceResult, reason string, err error) {
	if reason := r.notTheirs(); reason != "" {
		return nil, reason, nil
	}
	at, err := time.Parse(time.RFC3339, r.Created)
	if err != nil {
		return nil, "the review has no submission time", nil
	}
	email := strings.TrimSpace(r.Reviewer.Email)
	if !strings.Contains(email, "@") || len(email) > maxEmail {
		return nil, "the review has no email address", nil
	}
	properties := map[string]any{"reviewId": strconv.FormatInt(r.ID, 10)}
	if r.Rating >= 1 && r.Rating <= 5 {
		properties["rating"] = r.Rating
	}
	// A review of the store itself names no product.
	if r.Product > 0 {
		properties["productId"] = strconv.FormatInt(r.Product, 10)
		if name := []rune(strings.TrimSpace(r.ProductTitle)); len(name) != 0 {
			properties["productName"] = string(name[:min(len(name), maxName)])
		}
	}
	if r.VerifiedBuyer != nil {
		properties["verifiedBuyer"] = *r.VerifiedBuyer
	}
	claim, claimErr := json.Marshal(map[string]string{"email": email})
	recorded, recordedErr := json.Marshal(properties)
	if cmp.Or(claimErr, recordedErr) != nil {
		return nil, "", errResponse
	}
	id, occurred := messageID(r.ID), timestamppb.New(at)
	return []*v1.EventSourceResult{
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_IDENTIFY, MessageId: id, OccurredAt: occurred, Email: email,
			Operation: &v1.EventSourceResult_Identify{Identify: &v1.EventSourceIdentify{TraitsJson: claim}},
		},
		{
			Call: v1.EventSourceCall_EVENT_SOURCE_CALL_TRACK, MessageId: id, OccurredAt: occurred, Email: email,
			Operation: &v1.EventSourceResult_Track{Track: &v1.EventSourceTrack{Action: action, PropertiesJson: recorded}},
		},
	}, "", nil
}
