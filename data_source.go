package integrations

import (
	"errors"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func validateDataSource(provider Provider, manifest *v1.ProviderManifest) error {
	definition := manifest.GetDataSource()
	if manifest.GetOauth() != nil {
		if _, ok := provider.(OAuthExecutor); !ok {
			return errors.New("missing operation for OAuth authorization")
		}
	}
	if usesDataSourceAccount(manifest) {
		if _, ok := provider.(ConnectionChecker); !ok {
			return errors.New("missing operation for Data source account verification")
		}
	}
	if reception := definition.GetReceiveEvents(); reception != nil {
		switch reception.GetMode() {
		case v1.EventReceptionMode_EVENT_RECEPTION_MODE_FORWARDED:
			if _, ok := provider.(EventSourceNormalizer); !ok {
				return errors.New("missing operation for forwarded event reception")
			}
		case v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT:
			if _, ok := provider.(CallbackExecutor); !ok {
				return errors.New("missing operation for direct event reception")
			}
		default:
			return errors.New("invalid event reception mode")
		}
		if len(reception.GetConsentForms()) != 0 && reception.GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT {
			return errors.New("consent forms require direct event reception")
		}
		if err := validateConsentForms(reception.GetConsentForms()); err != nil {
			return err
		}
		if reception.GetAccountConsentForms() {
			if _, ok := provider.(ConsentFormLister); !ok || !usesDataSourceAccount(manifest) || len(reception.GetConsentForms()) != 0 ||
				reception.GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT {
				return errors.New("consent forms of an account require a direct account source that lists them")
			}
		}
		if reception.GetNotificationReferences() {
			if _, ok := provider.(NotificationResolver); !ok || !usesDataSourceAccount(manifest) ||
				reception.GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT {
				return errors.New("notification references require a direct account resolver")
			}
		}
	}

	topics := make(map[string]struct{})
	for _, topic := range definition.GetSubscriptionTopics() {
		if !validSourceResource(topics, topic.GetId(), topic.GetDisplayName()) {
			return errors.New("invalid or repeated subscription topic")
		}
		if _, ok := provider.(TopicSubscriber); !ok {
			return errors.New("missing operation for subscription management")
		}
		if definition.GetReceiveEvents().GetMode() != v1.EventReceptionMode_EVENT_RECEPTION_MODE_DIRECT ||
			!usesDataSourceAccount(manifest) {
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
			if _, ok := provider.(ImportStreamReader); !ok {
				return errors.New("missing operation for import stream")
			}
		default:
			return errors.New("invalid import stream reader")
		}
	}
	return nil
}

var sourceResourceID = regexp.MustCompile("^[a-z][a-z0-9_-]{0,63}$")

func validSourceResource(seen map[string]struct{}, id, name string) bool {
	_, exists := seen[id]
	if exists || !sourceResourceID.MatchString(id) || strings.TrimSpace(name) == "" {
		return false
	}
	seen[id] = struct{}{}
	return true
}

func usesDataSourceAccount(manifest *v1.ProviderManifest) bool {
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
