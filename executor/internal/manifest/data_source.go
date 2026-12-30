package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func validateDataSource(manifest *v1.ProviderManifest) error {
	definition := manifest.GetDataSource()
	if reception := definition.GetReceiveEvents(); reception != nil {
		switch reception.GetMode() {
		case v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED, v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT:
		default:
			return errors.New("invalid event reception mode")
		}
		if len(reception.GetConsentForms()) != 0 && reception.GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT {
			return errors.New("consent forms require direct event reception")
		}
		if err := validateConsentForms(reception.GetConsentForms()); err != nil {
			return err
		}
		directAccount := UsesDataSourceAccount(manifest) && reception.GetMode() == v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT
		if reception.GetAccountConsentForms() && (!directAccount || len(reception.GetConsentForms()) != 0) {
			return errors.New("consent forms of an account require a direct account source that lists them")
		}
		if reception.GetNotificationReferences() && !directAccount {
			return errors.New("notification references require a direct account source")
		}
		if name := reception.GetAddressSecretSetting(); name != "" {
			if len(definition.GetSubscriptionTopics()) == 0 {
				return errors.New("a secret of the address requires subscription topics")
			}
			if settings := reception.GetSettingsSchemaJson(); settings != "" {
				var schema struct{ Properties map[string]json.RawMessage }
				if err := json.Unmarshal([]byte(settings), &schema); err != nil {
					return fmt.Errorf("reception settings schema: %w", err)
				}
				if _, asked := schema.Properties[name]; asked {
					return errors.New("the settings schema asks for the secret of the address, which the caller makes")
				}
			}
		}
	}

	if definition.GetWonDeals() {
		if !UsesDataSourceAccount(manifest) {
			return errors.New("won deals require an account source")
		}
		if definition.GetReceiveEvents().GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT &&
			!slices.ContainsFunc(definition.GetImportStreams(), func(stream *v1.ImportStream) bool {
				return stream.GetReader() == v1.ImportReader_IMPORT_READER_EVENTS
			}) {
			return errors.New("won deals require a direct event reception or an import stream of events")
		}
	}

	topics := make(map[string]struct{})
	for _, topic := range definition.GetSubscriptionTopics() {
		if !validSourceResource(topics, topic.GetId(), topic.GetDisplayName()) {
			return errors.New("invalid or repeated subscription topic")
		}
		if definition.GetReceiveEvents().GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT ||
			!UsesDataSourceAccount(manifest) {
			return errors.New("subscription management requires a direct account source")
		}
	}

	streams := make(map[string]struct{})
	for _, stream := range definition.GetImportStreams() {
		if topic := stream.GetLiveTopicId(); topic != "" {
			if _, ok := topics[topic]; !ok || stream.GetReader() != v1.ImportReader_IMPORT_READER_ORDERS {
				return errors.New("invalid live topic for import stream")
			}
		}
		if interval := stream.GetReconcileInterval(); interval != nil &&
			(!stream.GetReadsChanges() || interval.CheckValid() != nil || interval.AsDuration() <= 0) {
			return errors.New("invalid reconciliation interval: only a stream that reads changes declares a positive one")
		}
		if !validSourceResource(streams, stream.GetId(), stream.GetDisplayName()) ||
			len(stream.GetSyncModes()) == 0 {
			return errors.New("invalid or repeated import stream")
		}
		modes := make(map[string]struct{})
		for _, mode := range stream.GetSyncModes() {
			if !validSourceResource(modes, mode, mode) {
				return errors.New("invalid or repeated import sync mode")
			}
		}
		switch stream.GetReader() {
		case v1.ImportReader_IMPORT_READER_CUSTOMERS, v1.ImportReader_IMPORT_READER_EVENTS, v1.ImportReader_IMPORT_READER_ORDERS:
		default:
			return errors.New("invalid import stream reader")
		}
	}
	return nil
}

var sourceResourceID = regexp.MustCompile("^[a-z][a-z0-9_-]{0,63}$")

// ValidResourceID tells whether id can be that of a topic, a stream or a form that a manifest names.
func ValidResourceID(id string) bool { return sourceResourceID.MatchString(id) }

func validSourceResource(seen map[string]struct{}, id, name string) bool {
	_, exists := seen[id]
	if exists || !ValidResourceID(id) || strings.TrimSpace(name) == "" {
		return false
	}
	seen[id] = struct{}{}
	return true
}

func UsesDataSourceAccount(manifest *v1.ProviderManifest) bool {
	definition := manifest.GetDataSource()
	connected := definition.GetReceiveEvents().GetMode() == v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT ||
		len(definition.GetSubscriptionTopics()) != 0 || len(definition.GetImportStreams()) != 0
	return connected && (manifest.GetOauth() != nil || manifest.GetAccountSchemaJson() != "")
}

func validateConsentForms(forms []*v1.ConsentForm) error {
	seen := make(map[string]struct{})
	for _, form := range forms {
		if !validSourceResource(seen, form.GetId(), form.GetDisplayName()) || len(form.GetQuestions()) == 0 {
			return errors.New("invalid or repeated consent form")
		}
		questions := make(map[string]struct{})
		for _, question := range form.GetQuestions() {
			if !validSourceResource(questions, question.GetId(), question.GetWording()) {
				return errors.New("invalid or repeated consent question")
			}
		}
	}
	return nil
}
