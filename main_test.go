package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSettings(t *testing.T) {
	for yaml, want := range map[string]settings{
		"enabled: true\npriority: 0\n":                             defaults,
		"enabled: true\nminutes_before_expiry: 30\nretries: 0\n":   with(30, 0),
		"{enabled: true, minutes_before_expiry: 1, retries: 10}\n": with(1, 10),
		"# minutes_before_expiry: 30\nenabled: true\n":             defaults,
		"store:\n  retries: 9\nminutes_before_expiry: 2880":        with(2880, 3),
		"minutes_before_expiry:\nretries:\n":                       defaults,
		"":                                                         defaults,
	} {
		if got, err := parseSettings([]byte(yaml)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: settings = %+v, error = %v, want %+v", yaml, got, err, want)
		}
	}
}

func TestGLMSettings(t *testing.T) {
	got, err := parseSettings([]byte("glm_api_keys:\n  - one\n  - \" two \"\n  - \"\"\nglm_host: open.bigmodel.cn\n"))
	if err != nil || !reflect.DeepEqual(got.GLMKeys, []string{"one", "two"}) || got.GLMHost != "open.bigmodel.cn" {
		t.Errorf("settings = %+v, error = %v", got, err)
	}
	// Keys go to this address, so only the two real ones are accepted.
	if got, err := parseSettings([]byte("glm_host: evil.example")); err == nil || got.GLMHost != "api.z.ai" {
		t.Errorf("settings = %+v, error = %v, want the default host and an error", got, err)
	}
	if _, err := parseSettings([]byte("glm_api_keys: " + glmKey)); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("error = %v, want one that does not quote the key", err)
	}
}

// A mistyped setting must not leave resets unprotected, or undo the other settings.
func TestUnusableSettingFallsBackToItsDefault(t *testing.T) {
	for yaml, want := range map[string]settings{
		"minutes_before_expiry: 0\nretries: 5":    with(2, 5),
		"minutes_before_expiry: 2881\nretries: 5": with(2, 5),
		"minutes_before_expiry: soon\nretries: 5": with(2, 5),
		"minutes_before_expiry: 30\nretries: -1":  with(30, 3),
		"minutes_before_expiry: 30\nretries: 11":  with(30, 3),
		"minutes_before_expiry: 30\nretries: [1]": with(30, 3),
	} {
		if got, err := parseSettings([]byte(yaml)); err == nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: settings = %+v, error = %v, want an error and %+v", yaml, got, err, want)
		}
	}
}

func TestRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(time.Hour)})
		s := &saver{host: h.call}
		t.Cleanup(s.stop)

		var reply struct {
			OK     bool
			Result struct {
				SchemaVersion int `json:"schema_version"`
				Metadata      struct {
					Name, Version, Author, GitHubRepository string
					ConfigFields                            []struct {
						Name, Type, Description string
						Default                 any
					}
				}
				Capabilities map[string]bool
			}
		}
		request, _ := json.Marshal(map[string]any{"config_yaml": []byte("minutes_before_expiry: 40\n"), "schema_version": 16})
		if err := json.Unmarshal(s.handle("plugin.register", request), &reply); err != nil || !reply.OK {
			t.Fatalf("reply = %+v, error = %v", reply, err)
		}
		// CLIProxyAPI refuses a plugin when any of these is empty or it has no capability.
		m := reply.Result.Metadata
		if m.Name == "" || m.Version == "" || m.Author == "" || m.GitHubRepository == "" || len(reply.Result.Capabilities) == 0 {
			t.Fatalf("incomplete registration: %+v", reply.Result)
		}
		form := map[string]any{}
		for _, field := range m.ConfigFields {
			form[field.Name] = field.Default
			// The CPAMC panel drops Default, so the help text has to name it.
			if _, list := field.Default.([]any); !list && !strings.Contains(field.Description, fmt.Sprintf("Default %v.", field.Default)) {
				t.Errorf("%s: help text %q does not name the default %v", field.Name, field.Description, field.Default)
			}
		}
		if form["minutes_before_expiry"] != 2.0 || form["retries"] != 3.0 || form["glm_host"] != "api.z.ai" || len(form) != 4 {
			t.Fatalf("settings form = %+v", form)
		}

		at(start, 21*time.Minute)
		h.with(func() {
			if h.codex.used("soon").IsZero() {
				t.Fatal("the configured 40 minutes were not applied")
			}
			if log := strings.Join(h.log, "\n"); !strings.Contains(log, "codex account acct-1: next banked reset expires ") ||
				!strings.Contains(log, ", to be used 40 min before") {
				t.Fatalf("log = %q, want the plan for the Codex account", h.log)
			}
		})
	})
}

func TestBadSettingIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost()
		s := &saver{host: h.call}
		t.Cleanup(s.stop)
		request, _ := json.Marshal(map[string]any{"config_yaml": []byte("minutes_before_expiry: soon\n")})
		s.handle("plugin.register", request)
		synctest.Wait()
		h.with(func() {
			if log := strings.Join(h.log, "\n"); !strings.Contains(log, "minutes_before_expiry") {
				t.Fatalf("log = %q, want the setting named", log)
			}
		})
	})
}

func TestQuiesceStopsThePlugin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(time.Hour)})
		s := watch(t, h)
		at(start, time.Minute)
		if reply := string(s.handle("plugin.quiesce", []byte("{}"))); !strings.Contains(reply, `"ok":true`) {
			t.Fatalf("reply = %s", reply)
		}
		at(start, time.Hour)
		h.with(func() {
			if !h.codex.used("soon").IsZero() {
				t.Fatal("still running after it was told to stop")
			}
		})
	})
}

func TestOtherMethods(t *testing.T) {
	s := &saver{host: newHost().call}
	if reply := string(s.handle("management.register", nil)); !strings.Contains(reply, `"ok":true`) {
		t.Errorf("management.register = %s", reply)
	}
	if reply := string(s.handle("model.register", nil)); !strings.Contains(reply, `"ok":false`) || !strings.Contains(reply, "unknown_method") {
		t.Errorf("unknown method = %s", reply)
	}
}
