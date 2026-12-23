package main

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSettings(t *testing.T) {
	for yaml, want := range map[string]time.Duration{
		"enabled: true\npriority: 0\n":                                    2 * time.Minute,
		"enabled: true\nminutes_before_expiry: 30\n":                      30 * time.Minute,
		"{enabled: true, minutes_before_expiry: 1}\n":                     time.Minute,
		"# minutes_before_expiry: 30\nenabled: true\n":                    2 * time.Minute,
		"store:\n  minutes_before_expiry: 9\nminutes_before_expiry: 2880": 48 * time.Hour,
		"minutes_before_expiry:\n":                                        2 * time.Minute,
		"":                                                                2 * time.Minute,
	} {
		if got, err := parseLead([]byte(yaml)); err != nil || got != want {
			t.Errorf("%q: lead = %v, error = %v, want %v", yaml, got, err, want)
		}
	}
}

// A mistyped setting must not leave resets unprotected.
func TestUnusableSettingFallsBackToTheDefault(t *testing.T) {
	for _, value := range []string{"0", "-5", "2881", "soon", "[1]"} {
		got, err := parseLead([]byte("minutes_before_expiry: " + value))
		if err == nil || got != 2*time.Minute {
			t.Errorf("%s: lead = %v, error = %v, want an error and 2m", value, got, err)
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
						Default                 int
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
		if len(m.ConfigFields) != 1 || m.ConfigFields[0].Name != "minutes_before_expiry" || m.ConfigFields[0].Default != 2 {
			t.Fatalf("settings form = %+v", m.ConfigFields)
		}

		at(start, 21*time.Minute)
		h.with(func() {
			if h.codex.used("soon").IsZero() {
				t.Fatal("the configured 40 minutes were not applied")
			}
			if want := "codex account acct-1: next banked reset expires "; !strings.Contains(h.log[0]+h.log[1], want) ||
				!strings.Contains(h.log[0]+h.log[1], ", to be used 40 min before") {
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
