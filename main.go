// Reset Saver is a CLIProxyAPI plugin that uses banked usage-limit resets shortly before
// they expire, so that none is lost because someone forgot it. It covers Codex, Claude,
// Antigravity and the GLM Coding Plan.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	maxMinutes = 48 * 60 // OpenAI accepts a reset with barely any usage only in its last 48 hours
	maxRetries = 10
)

var version = "0.0.0-dev" // set by the release build

// settings are the user's choices, from plugins.configs.reset-saver in config.yaml.
type settings struct {
	Minutes int      `yaml:"minutes_before_expiry"`
	Retries int      `yaml:"retries"`
	GLMKeys []string `yaml:"glm_api_keys"`
	GLMHost string   `yaml:"glm_host"`
}

var defaults = settings{Minutes: 2, Retries: 3, GLMHost: glmHosts[0]}

var glmHosts = []string{"api.z.ai", "open.bigmodel.cn"} // international and China

// handle answers one call from CLIProxyAPI.
func (s *saver) handle(method string, request []byte) []byte {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		var config struct {
			YAML []byte `json:"config_yaml"`
		}
		_ = json.Unmarshal(request, &config) // without settings the defaults apply
		choice, err := parseSettings(config.YAML)
		if err != nil {
			s.log("warn", "using the default instead: "+err.Error())
		}
		s.start(choice)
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
			"ConfigFields": []any{
				field("minutes_before_expiry", "integer", defaults.Minutes,
					fmt.Sprintf("Use a banked reset this many minutes before it expires (1 to %d).", maxMinutes)),
				field("retries", "integer", defaults.Retries,
					fmt.Sprintf("How often to try again if a reset could not be used (0 to %d). The tries are spread evenly over the minutes above.", maxRetries)),
				field("glm_api_keys", "array", []string{},
					"GLM Coding Plan API keys whose reset cards should be used too. They are needed here because CLIProxyAPI does not share its own API keys with plugins."),
				field("glm_host", "enum", defaults.GLMHost,
					"Where the GLM keys belong: api.z.ai (international) or open.bigmodel.cn (China).", glmHosts...),
			},
		},
		// The plugin works in the background. CLIProxyAPI only accepts plugins that declare
		// a capability, and this one costs nothing: it registers no pages or routes.
		"capabilities": map[string]bool{"management_api": true},
	}
}

func field(name, kind string, value any, description string, choices ...string) any {
	if kind != "array" { // the CPAMC panel drops Default, so the help text has to name it
		description += fmt.Sprintf(" Default %v.", value)
	}
	return map[string]any{"Name": name, "Type": kind, "Default": value, "Description": description, "EnumValues": choices}
}

func success(result any) []byte {
	raw, _ := json.Marshal(map[string]any{"ok": true, "result": result}) // only fixed values, cannot fail
	return raw
}

// parseSettings replaces anything unusable by its default and reports it, so that a typing
// mistake neither leaves resets unprotected nor undoes the other settings.
func parseSettings(config []byte) (settings, error) {
	choice := defaults
	err := yaml.Unmarshal(config, &choice)
	if err != nil {
		// Fixed text, because the library quotes the value and that can be an API key.
		err = errors.New("a setting has the wrong type: minutes_before_expiry and retries are whole numbers, glm_api_keys is a list")
	}
	if choice.Minutes < 1 || choice.Minutes > maxMinutes {
		choice.Minutes = defaults.Minutes
		err = errors.Join(err, fmt.Errorf("minutes_before_expiry must be 1 to %d", maxMinutes))
	}
	if choice.Retries < 0 || choice.Retries > maxRetries {
		choice.Retries = defaults.Retries
		err = errors.Join(err, fmt.Errorf("retries must be 0 to %d", maxRetries))
	}
	if !slices.Contains(glmHosts, choice.GLMHost) {
		choice.GLMHost = defaults.GLMHost
		err = errors.Join(err, fmt.Errorf("glm_host must be %s", strings.Join(glmHosts, " or ")))
	}
	for i, key := range choice.GLMKeys {
		choice.GLMKeys[i] = strings.TrimSpace(key)
	}
	choice.GLMKeys = slices.DeleteFunc(choice.GLMKeys, func(key string) bool { return key == "" })
	return choice, err
}

// due is how long before its expiry a reset gets its next try, after the given number of
// tries. They are spread evenly over the lead time so that all of them fit. When none is left
// it is 0, which no reset reaches before it expires.
func (c settings) due(tries int) time.Duration {
	total := c.Retries + 1
	return time.Duration(c.Minutes) * time.Minute * time.Duration(max(0, total-tries)) / time.Duration(total)
}
