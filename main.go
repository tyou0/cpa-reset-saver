// Reset Saver is a CLIProxyAPI plugin that uses banked Codex and Claude usage-limit
// resets shortly before they expire, so that none is lost because someone forgot it.
package main

import (
	"encoding/json"
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultMinutes = 2
	maxMinutes     = 48 * 60 // OpenAI accepts a reset with barely any usage only in its last 48 hours
)

var version = "0.0.0-dev" // set by the release build

// handle answers one call from CLIProxyAPI.
func (s *saver) handle(method string, request []byte) []byte {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		var config struct {
			YAML []byte `json:"config_yaml"`
		}
		err := json.Unmarshal(request, &config)
		lead := defaultMinutes * time.Minute
		if err == nil {
			lead, err = parseLead(config.YAML)
		}
		if err != nil {
			s.log("warn", fmt.Sprintf("using the default of %d minutes: %v", defaultMinutes, err))
		}
		s.start(lead)
		return success(registration())
	case "plugin.quiesce":
		s.stop()
		return success(struct{}{})
	case "management.register":
		return success(struct{}{})
	}
	return []byte(`{"ok":false,"error":{"code":"unknown_method","message":"unknown method"}}`)
}

func registration() any {
	return map[string]any{
		"schema_version": 1,
		"metadata": map[string]any{
			"Name":             "Reset Saver",
			"Version":          version,
			"Author":           "tyou0",
			"GitHubRepository": "https://github.com/tyou0/cpa-reset-saver",
			"ConfigFields": []any{map[string]any{
				"Name":        "minutes_before_expiry",
				"Type":        "integer",
				"Default":     defaultMinutes,
				"Description": fmt.Sprintf("Use a banked reset this many minutes before it expires (1 to %d).", maxMinutes),
			}},
		},
		// The plugin works in the background. CLIProxyAPI only accepts plugins that declare
		// a capability, and this one costs nothing: it registers no pages or routes.
		"capabilities": map[string]bool{"management_api": true},
	}
}

func success(result any) []byte {
	raw, _ := json.Marshal(map[string]any{"ok": true, "result": result}) // only fixed values, cannot fail
	return raw
}

// parseLead reads how long before its expiry a reset should be used. Anything unusable gives
// the default along with the error, so that a typing mistake does not leave resets unprotected.
func parseLead(config []byte) (time.Duration, error) {
	settings := struct {
		Minutes int `yaml:"minutes_before_expiry"`
	}{defaultMinutes}
	if err := yaml.Unmarshal(config, &settings); err != nil {
		return defaultMinutes * time.Minute, fmt.Errorf("minutes_before_expiry: %w", err)
	}
	if settings.Minutes < 1 || settings.Minutes > maxMinutes {
		return defaultMinutes * time.Minute, fmt.Errorf("minutes_before_expiry must be 1 to %d", maxMinutes)
	}
	return time.Duration(settings.Minutes) * time.Minute, nil
}
