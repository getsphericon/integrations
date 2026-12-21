package integrations

import (
	"errors"
	"regexp"
	"strings"

	v1 "github.com/getsphericon/integrations/gen/integration/v1"
)

func validateDataSource(provider Provider, definition *v1.DataSourceDefinition) error {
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
	}

	topics := make(map[string]struct{})
	for _, topic := range definition.GetSubscriptionTopics() {
		if !validSourceResource(topics, topic.GetId(), topic.GetDisplayName()) {
			return errors.New("invalid or repeated subscription topic")
		}
		if _, ok := provider.(OrderSubscriber); !ok {
			return errors.New("missing operation for subscription management")
		}
	}

	streams := make(map[string]struct{})
	for _, stream := range definition.GetImportStreams() {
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
		case v1.ImportReader_IMPORT_READER_CUSTOMERS:
			if _, ok := provider.(CustomerReader); !ok {
				return errors.New("missing operation for customer import")
			}
		case v1.ImportReader_IMPORT_READER_ORDERS:
			if _, ok := provider.(OrderReader); !ok {
				return errors.New("missing operation for order import")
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
