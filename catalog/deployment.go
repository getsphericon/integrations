package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

type deploymentOptions struct {
	metaEndpoint, plivoEndpoint, telegramAPIURL, twilioEndpoint, vonageEndpoint   string
	clickhouseAllowPrivateHosts, postgresAllowPrivateHosts, smtpAllowPrivateHosts bool
}

func parseDeploymentOptions(raw string) (deploymentOptions, error) {
	var options deploymentOptions
	if raw == "" {
		return options, nil
	}
	var providers map[string]map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &providers) != nil || providers == nil {
		return options, errors.New("provider options must be a JSON object of objects keyed by Provider ID")
	}

	endpoints := map[string]struct {
		key   string
		value *string
	}{
		"meta":     {"endpoint", &options.metaEndpoint},
		"plivo":    {"endpoint", &options.plivoEndpoint},
		"telegram": {"apiURL", &options.telegramAPIURL},
		"twilio":   {"endpoint", &options.twilioEndpoint},
		"vonage":   {"endpoint", &options.vonageEndpoint},
	}
	for id, fields := range providers {
		if endpoint, ok := endpoints[id]; ok {
			if err := readOption(id, fields, endpoint.key, endpoint.value); err != nil {
				return options, err
			}
			if len(fields) != 0 && !validEndpoint(*endpoint.value) {
				return options, fmt.Errorf("provider option %s.%s must be an absolute HTTP or HTTPS URL without credentials, query or fragment", id, endpoint.key)
			}
			continue
		}
		private, ok := map[string]*bool{
			"clickhouse": &options.clickhouseAllowPrivateHosts, "postgres": &options.postgresAllowPrivateHosts, "smtp": &options.smtpAllowPrivateHosts,
		}[id]
		if !ok {
			return options, errors.New("provider options contain an unknown Provider ID")
		}
		if err := readOption(id, fields, "allowPrivateHosts", private); err != nil {
			return options, err
		}
	}
	return options, nil
}

func readOption[T string | bool](id string, fields map[string]json.RawMessage, key string, value *T) error {
	if fields == nil {
		return fmt.Errorf("provider options for %s must be an object", id)
	}
	raw, ok := fields[key]
	if len(fields) > 1 || len(fields) == 1 && !ok {
		return fmt.Errorf("unknown option for %s (supported option: %s.%s)", id, id, key)
	}
	if ok && (string(raw) == "null" || json.Unmarshal(raw, value) != nil) {
		return fmt.Errorf("provider option %s.%s must be a JSON %T", id, key, *value)
	}
	return nil
}

func validEndpoint(raw string) bool {
	endpoint, err := url.Parse(raw)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.ForceQuery || endpoint.RawQuery != "" || strings.Contains(raw, "#") ||
		strings.HasSuffix(endpoint.Host, ":") || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	if port := endpoint.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		return err == nil && n != 0
	}
	return true
}
