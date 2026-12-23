package main

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const lead = 2 * time.Minute

// watch runs the plugin's background loop on a fake clock until the test ends.
func watch(t *testing.T, h *fakeHost) *saver {
	s := &saver{host: h.call}
	s.start(lead)
	t.Cleanup(s.stop)
	return s
}

// at moves the fake clock to start+offset and lets the plugin settle.
func at(start time.Time, offset time.Duration) {
	time.Sleep(time.Until(start.Add(offset)))
	synctest.Wait()
}

func TestCodexResetIsUsedInsideTheLeadTimeAndNotBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		expiry := start.Add(5*time.Hour + 3*time.Minute) // so that an hourly check lands just before the lead time
		h := codexHost(&codexCredit{id: "later", expires: expiry.Add(24 * time.Hour)}, &codexCredit{id: "soon", expires: expiry})
		watch(t, h)

		at(expiry, -2*time.Minute-time.Second)
		h.with(func() {
			if used := h.codex.used("soon"); !used.IsZero() {
				t.Fatalf("used %v before expiry, want no earlier than 2 minutes", expiry.Sub(used))
			}
		})
		at(expiry, 0)
		h.with(func() {
			if left := expiry.Sub(h.codex.used("soon")); left > 2*time.Minute || left < 90*time.Second {
				t.Fatalf("used %v before expiry, want just under 2 minutes", left)
			}
			if !h.codex.used("later").IsZero() {
				t.Fatal("used a reset that still has a day left")
			}
		})
	})
}

func TestClaudeResetIsUsedInsideTheLeadTimeAndNotBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		expiry := start.Add(5*time.Hour + 3*time.Minute) // so that an hourly check lands just before the lead time
		h := claudeHost(expiry)
		watch(t, h)

		at(expiry, -2*time.Minute-time.Second)
		h.with(func() {
			if len(h.claude.usedAt) != 0 {
				t.Fatalf("used %v before expiry, want no earlier than 2 minutes", expiry.Sub(h.claude.usedAt[0]))
			}
		})
		at(expiry, 0)
		h.with(func() {
			if len(h.claude.usedAt) != 1 {
				t.Fatalf("resets used = %d, want 1", len(h.claude.usedAt))
			}
		})
	})
}

func TestRoutingResumesAfterAReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(time.Minute)})
		watch(t, h)
		at(start, time.Minute)
		h.with(func() {
			if len(h.cooldowns) != 1 || h.cooldowns[0] != "acct-1" {
				t.Fatalf("cooldowns cleared = %v, want acct-1 once", h.cooldowns)
			}
		})
	})
}

// The provider applied the reset but its answer was lost, and the list is down too. The
// retry must repeat the request ID so the provider can recognise it.
func TestLostReplyIsRetriedWithTheSameRequestID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(2 * time.Minute)})
		h.codex.loseReplies = 1
		h.codex.listBreaks = true
		watch(t, h)
		at(start, 2*time.Minute)
		h.with(func() {
			if ids := h.codex.requestIDs; len(ids) != 2 || ids[0] != ids[1] {
				t.Fatalf("request IDs = %q, want the same ID sent twice", ids)
			}
		})
	})
}

// With the reset gone from the list there is nothing to retry, but the account has fresh
// limits that routing must learn about.
func TestRoutingResumesWhenTheReplyIsLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(2 * time.Minute)})
		h.codex.loseReplies = 1
		watch(t, h)
		at(start, 2*time.Minute)
		h.with(func() {
			if len(h.codex.requestIDs) != 1 || len(h.cooldowns) != 1 {
				t.Fatalf("claims = %d, cooldowns cleared = %d, want 1 and 1", len(h.codex.requestIDs), len(h.cooldowns))
			}
		})
	})
}

// OpenAI keeps a reset when there is nothing to clear. Usage can still appear before it expires.
func TestDeclinedCodexResetIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(2 * time.Minute)})
		h.codex.usedPercent = 0
		watch(t, h)
		at(start, 45*time.Second)
		h.with(func() { h.codex.usedPercent = 3 })
		at(start, 2*time.Minute)
		h.with(func() {
			if h.codex.used("soon").IsZero() {
				t.Fatal("reset expired unused although usage appeared 75 seconds before expiry")
			}
			ids := h.codex.requestIDs
			if len(ids) > 5 {
				t.Fatalf("asked the provider %d times in two minutes, want a handful", len(ids))
			}
			if ids[0] == ids[len(ids)-1] {
				t.Fatal("a new attempt after a clear refusal reused the old request ID")
			}
		})
	})
}

func TestExpiredResetIsLeftAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(time.Minute)})
		h.codex.usedPercent = 0 // so it expires unused, and the list goes on offering it
		watch(t, h)
		at(start, time.Minute)
		var tries int
		h.with(func() { tries = len(h.codex.requestIDs) })
		at(start, 5*time.Hour)
		h.with(func() {
			if tries == 0 || len(h.codex.requestIDs) != tries {
				t.Fatalf("tried %d times before expiry and %d times after", tries, len(h.codex.requestIDs)-tries)
			}
		})
	})
}

// Some Claude grants only work once a limit is reached.
func TestDeclinedClaudeResetIsTriedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := claudeHost(start.Add(2 * time.Minute))
		h.claude.needsLimit = true
		watch(t, h)
		at(start, 50*time.Second)
		h.with(func() { h.claude.atLimit = true })
		at(start, 2*time.Minute)
		h.with(func() {
			if len(h.claude.usedAt) != 1 {
				t.Fatalf("resets used = %d, want 1", len(h.claude.usedAt))
			}
		})
	})
}

func TestOutageAtTheDeadlineIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(time.Hour)})
		watch(t, h)
		at(start, 57*time.Minute)
		h.with(func() { h.outages = 3 })
		at(start, time.Hour)
		h.with(func() {
			if h.codex.used("soon").IsZero() {
				t.Fatal("reset expired unused after a brief outage")
			}
		})
	})
}

// Docker and WSL clocks can drift by minutes after the machine sleeps. The provider's clock decides.
func TestExpiryIsJudgedByTheProvidersClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(3 * time.Hour)})
		h.clockSkew = 5 * time.Minute // the reset really expires 5 minutes before our clock says so
		watch(t, h)
		at(start, 3*time.Hour)
		h.with(func() {
			if h.codex.used("soon").IsZero() {
				t.Fatal("reset expired unused because the local clock was behind")
			}
		})
	})
}

// The host's HTTP callback has no timeout, so a stuck connection must not use up the last two minutes.
func TestStuckRequestDoesNotCostTheReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(time.Hour)})
		watch(t, h)
		at(start, 57*time.Minute)
		stuck := make(chan struct{})
		t.Cleanup(func() { close(stuck) })
		h.with(func() { h.hang = map[string]chan struct{}{"chatgpt.com": stuck} })
		at(start, 58*time.Minute+20*time.Second)
		h.with(func() { h.hang = nil })
		at(start, time.Hour)
		h.with(func() {
			if h.codex.used("soon").IsZero() {
				t.Fatal("reset expired unused after one stuck request")
			}
		})
	})
}

func TestSlowAccountDoesNotDelayAnother(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		expiry := start.Add(2 * time.Minute)
		h := claudeHost(expiry)
		h.codex.credits = []*codexCredit{{id: "soon", expires: expiry}}
		stuck := make(chan struct{})
		t.Cleanup(func() { close(stuck) })
		h.hang = map[string]chan struct{}{"chatgpt.com": stuck}
		watch(t, h)
		at(start, time.Second)
		h.with(func() {
			if len(h.claude.usedAt) != 1 {
				t.Fatal("the Claude account waited for a stuck Codex account")
			}
		})
	})
}

func TestOnlyEnabledSubscriptionAccountsAreUsed(t *testing.T) {
	for name, change := range map[string]map[string]any{
		"disabled account":  {"disabled": true},
		"API key in config": {"path": ""},
		"other provider":    {"provider": "gemini"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				h := codexHost(&codexCredit{id: "soon", expires: start.Add(time.Minute)})
				maps.Copy(h.files[0], change)
				watch(t, h)
				at(start, time.Minute)
				h.with(func() {
					if !h.codex.used("soon").IsZero() {
						t.Fatal("spent a reset on an account that is not in use")
					}
				})
			})
		})
	}
}

// CLIProxyAPI loads plugins before its accounts, and accounts can be signed in at any time.
func TestAccountsThatAppearLaterAreWatched(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(time.Hour)})
		files := h.files
		h.files = nil
		watch(t, h)
		at(start, 30*time.Minute)
		h.with(func() {
			if n := strings.Count(strings.Join(h.log, "\n"), "auth directory is unavailable"); n != 1 {
				t.Fatalf("logged the missing account list %d times, want once", n)
			}
			h.files = files
		})
		at(start, time.Hour)
		h.with(func() {
			if h.codex.used("soon").IsZero() {
				t.Fatal("never looked at an account that appeared after startup")
			}
		})
	})
}

func TestQuietAccountsAreReadHourlyAndLoggedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := newHost()
		watch(t, h)
		at(start, 24*time.Hour-time.Minute)
		h.with(func() {
			if h.requests != 48 {
				t.Errorf("requests in a day = %d, want 24 for each of 2 accounts", h.requests)
			}
			if len(h.log) != 2 {
				t.Errorf("log = %q, want one line per account", h.log)
			}
		})
	})
}

func TestClaudeAccountWithoutGrants(t *testing.T) {
	for name, test := range map[string]struct {
		reply map[string]any
		want  string
	}{
		"not offered":       {map[string]any{"five_hour": nil}, "claude account acct-2: no banked resets"},
		"not eligible":      {map[string]any{"cedar_ember": map[string]any{"eligible": false, "ineligible_reason": "tier"}}, "claude account acct-2: no banked resets"},
		"client is too old": {map[string]any{"cedar_ember": map[string]any{"eligible": false, "ineligible_reason": "cli_version"}}, "update this plugin"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				h := claudeHost(start.Add(time.Minute))
				h.claude.reply = test.reply
				watch(t, h)
				at(start, time.Minute)
				h.with(func() {
					if log := strings.Join(h.log, "\n"); !strings.Contains(log, test.want) {
						t.Fatalf("log = %s, want %q", log, test.want)
					}
				})
			})
		})
	}
}

func TestTokensNeverReachTheLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := claudeHost(start.Add(time.Minute))
		h.codex = fakeCodex{credits: []*codexCredit{{id: "soon", expires: start.Add(time.Minute)}}, usedPercent: 40, loseReplies: 1, listBreaks: true}
		watch(t, h)
		at(start, time.Hour)
		h.with(func() {
			if log := strings.Join(h.log, "\n"); strings.Contains(log, token) || len(h.log) < 5 {
				t.Fatalf("log = %s, want several lines without the token", log)
			}
		})
	})
}

// CLIProxyAPI reconfigures every plugin whenever any setting changes.
func TestSettingsChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		expiry := start.Add(20 * time.Minute)
		h := codexHost(&codexCredit{id: "soon", expires: expiry})
		s := watch(t, h)
		at(start, time.Minute)

		var before int
		h.with(func() { before = h.requests })
		s.start(lead)
		at(start, 2*time.Minute)
		h.with(func() {
			if h.requests != before {
				t.Fatal("an unrelated settings change read every account again")
			}
		})

		s.start(18 * time.Minute)
		at(start, 3*time.Minute)
		h.with(func() {
			if h.codex.used("soon").IsZero() {
				t.Fatal("a longer lead time was not applied")
			}
		})
	})
}

func TestNothingHappensAfterStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(time.Hour)})
		s := watch(t, h)
		at(start, time.Minute)
		s.stop()
		at(start, 59*time.Minute)
		h.with(func() {
			if !h.codex.used("soon").IsZero() {
				t.Fatal("used a reset after the plugin was switched off")
			}
		})
		s.start(lead)
		at(start, time.Hour)
		h.with(func() {
			if h.codex.used("soon").IsZero() {
				t.Fatal("did not resume after the plugin was switched on again")
			}
		})
	})
}

// An unrecovered panic in a plugin ends the whole proxy process.
func TestBugInOneAccountDoesNotStopTheOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		healthy := providers["codex"]
		broken := healthy
		broken.list = func(fetch) ([]reset, error) { panic("bug") }
		providers["codex"] = broken
		t.Cleanup(func() { providers["codex"] = healthy })

		h := claudeHost(start.Add(time.Hour))
		watch(t, h)
		at(start, time.Hour)
		h.with(func() {
			if len(h.claude.usedAt) != 1 {
				t.Fatalf("Claude resets used = %d, want 1", len(h.claude.usedAt))
			}
			if n := strings.Count(strings.Join(h.log, "\n"), "internal error"); n != 7 {
				t.Fatalf("logged the bug %d times in an hour, want at the start and every 10 minutes", n)
			}
		})
	})
}

// If OpenAI renames the list, "no banked resets" would hide that resets are being lost.
func TestUnrecognisedReplyIsNotTakenForNoResets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost()
		h.codex.renamed = true
		watch(t, h)
		synctest.Wait()
		h.with(func() {
			if log := strings.Join(h.log, "\n"); !strings.Contains(log, "codex account acct-1: could not read banked resets") {
				t.Fatalf("log = %s, want the unreadable reply reported", log)
			}
		})
	})
}

// Some people run hundreds of accounts from one address.
func TestAccountsAreReadAFewAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := newHost()
		h.files = nil
		for i := range 100 {
			index := fmt.Sprint("acct-", i)
			h.files = append(h.files, map[string]any{"auth_index": index, "provider": "codex", "path": "/auths/x.json"})
			h.credentials[index] = map[string]any{"access_token": token, "account_id": "workspace-1"}
		}
		stuck := make(chan struct{})
		h.hang = map[string]chan struct{}{"chatgpt.com": stuck}
		watch(t, h)
		at(start, time.Second)
		h.with(func() {
			if h.requests > 10 {
				t.Errorf("%d requests at the same time, want a few", h.requests)
			}
			h.hang = nil
		})
		close(stuck)
		at(start, time.Minute)
		h.with(func() {
			if h.requests != 100 {
				t.Errorf("read %d accounts within a minute, want all 100", h.requests)
			}
		})
	})
}
