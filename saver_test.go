package main

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// watch runs the plugin's background loop on a fake clock until the test ends.
func watch(t *testing.T, h *fakeHost) *saver { return watchWith(t, h, defaults) }

func watchWith(t *testing.T, h *fakeHost, choice settings) *saver {
	s := &saver{host: h.call}
	s.start(choice)
	t.Cleanup(s.stop)
	return s
}

func with(minutes, retries int) settings {
	choice := defaults
	choice.Minutes, choice.Retries = minutes, retries
	return choice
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

func TestAntigravityResetIsUsedInsideTheLeadTimeAndNotBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiry := time.Now().Add(5*time.Hour + 3*time.Minute)
		h := newHost()
		h.antigravity = fakeAntigravity{expires: expiry, usedPercent: 90}
		watch(t, h)
		at(expiry, -2*time.Minute-time.Second)
		h.with(func() {
			if len(h.antigravity.usedAt) != 0 {
				t.Fatalf("used %v before expiry, want no earlier than 2 minutes", expiry.Sub(h.antigravity.usedAt[0]))
			}
		})
		at(expiry, 0)
		h.with(func() {
			if len(h.antigravity.usedAt) != 1 || len(h.cooldowns) != 1 || h.cooldowns[0] != "acct-3" {
				t.Fatalf("resets used = %d, cooldowns cleared = %v, want 1 and acct-3", len(h.antigravity.usedAt), h.cooldowns)
			}
			// The simulator also lists a reset without an expiry, which is never about to expire.
			if want := "antigravity account acct-3: next banked reset expires " + expiry.Local().Format("2006-01-02 15:04"); !strings.Contains(strings.Join(h.log, "\n"), want) {
				t.Errorf("log = %q, want %q", h.log, want)
			}
		})
	})
}

// Google only accepts a claim once most of the quota is used, and can refuse inside an HTTP 200 reply.
func TestDeclinedAntigravityResetIsTriedAgain(t *testing.T) {
	for name, inBand := range map[string]bool{"HTTP 400": false, "HTTP 200": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				h := newHost()
				h.antigravity = fakeAntigravity{expires: start.Add(2 * time.Minute), usedPercent: 50, inBand: inBand}
				watch(t, h)
				at(start, 40*time.Second)
				h.with(func() {
					if log := strings.Join(h.log, "\n"); !strings.Contains(log, "try 1 of 4: the provider did not apply the reset") || !strings.Contains(log, "Usage is below the threshold") {
						t.Errorf("log = %s, want the reason", log)
					}
					h.antigravity.usedPercent = 85
				})
				at(start, 2*time.Minute)
				h.with(func() {
					if len(h.antigravity.usedAt) != 1 {
						t.Fatalf("resets used = %d, want 1", len(h.antigravity.usedAt))
					}
				})
			})
		})
	}
}

func withGLM(host string) settings {
	choice := defaults
	choice.GLMKeys, choice.GLMHost = []string{glmKey}, host
	return choice
}

func TestGLMResetCardsAreUsedInsideTheLeadTimeAndNotBefore(t *testing.T) {
	for _, host := range []string{"api.z.ai", "open.bigmodel.cn"} {
		t.Run(host, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				expiry := time.Now().Add(5*time.Hour + 3*time.Minute)
				h := newHost()
				h.glm = fakeGLM{host: host, session: expiry, week: expiry.Add(24 * time.Hour)}
				watchWith(t, h, withGLM(host))
				at(expiry, -2*time.Minute-time.Second)
				h.with(func() {
					if len(h.glm.used) != 0 {
						t.Fatal("used a card more than 2 minutes before it expires")
					}
				})
				at(expiry, 0)
				h.with(func() {
					if fmt.Sprint(h.glm.used) != "[FIVE_HOUR]" {
						t.Fatalf("cards used = %v, want the 5-hour card only", h.glm.used)
					}
				})
				at(expiry, 24*time.Hour)
				h.with(func() {
					if fmt.Sprint(h.glm.used) != "[FIVE_HOUR WEEK]" {
						t.Fatalf("cards used = %v, want the weekly card too", h.glm.used)
					}
					if len(h.cooldowns) != 0 {
						t.Errorf("cooldowns cleared = %v, but CLIProxyAPI has no account for this key", h.cooldowns)
					}
				})
			})
		})
	}
}

// Z.ai may accept a card when there is nothing left to refill, so the second one has to wait.
func TestCardsExpiringTogetherAreNotUsedBackToBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		expiry := start.Add(time.Hour)
		h := newHost()
		h.glm = fakeGLM{host: "api.z.ai", session: expiry, week: expiry}
		watchWith(t, h, withGLM("api.z.ai"))
		at(expiry, 0)
		h.with(func() {
			if len(h.glm.usedAt) != 2 {
				t.Fatalf("cards used = %v, want both", h.glm.used)
			}
			if gap := h.glm.usedAt[1].Sub(h.glm.usedAt[0]); gap < 25*time.Second {
				t.Fatalf("used the second card %v after the first, want it to wait for the next turn", gap)
			}
		})
	})
}

// Z.ai answers HTTP 200 even when it did not apply the card.
func TestUnsuccessfulGLMReplyIsNotTakenForAReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := newHost()
		h.glm = fakeGLM{host: "api.z.ai", week: start.Add(2 * time.Minute), busy: 2}
		watchWith(t, h, withGLM("api.z.ai"))
		at(start, 2*time.Minute)
		h.with(func() {
			if fmt.Sprint(h.glm.used) != "[WEEK]" {
				t.Fatalf("cards used = %v, want the weekly card on the third try", h.glm.used)
			}
			if log := strings.Join(h.log, "\n"); !strings.Contains(log, "glm key 1: try 2 of 4: the provider did not apply the reset: please try again later") {
				t.Errorf("log = %s, want both refusals with the reason", log)
			}
		})
	})
}

func TestTruncatedGLMListIsNotTakenForNoCards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost()
		h.glm = fakeGLM{host: "api.z.ai", broken: true}
		watchWith(t, h, withGLM("api.z.ai"))
		synctest.Wait()
		h.with(func() {
			if log := strings.Join(h.log, "\n"); !strings.Contains(log, "glm key 1: could not read banked resets") {
				t.Fatalf("log = %s, want the unreadable reply reported", log)
			}
		})
	})
}

func TestGLMCardsDoNotDependOnTheAccountList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := newHost()
		h.files = nil // CLIProxyAPI cannot list its accounts
		h.glm = fakeGLM{host: "api.z.ai", week: start.Add(2 * time.Minute)}
		watchWith(t, h, withGLM("api.z.ai"))
		at(start, 2*time.Minute)
		h.with(func() {
			if len(h.glm.used) != 1 {
				t.Fatal("the card expired unused")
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

// HTTP 403 is an answer: nothing was spent, so routing has nothing to learn and the next try is new.
func TestRefusedRequestIsAClearAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		h := codexHost(&codexCredit{id: "soon", expires: start.Add(2 * time.Minute)})
		h.codex.forbidden = 1
		watch(t, h)
		at(start, 10*time.Second)
		h.with(func() {
			if len(h.cooldowns) != 0 {
				t.Error("cleared the cooldown although nothing was reset")
			}
			if log := strings.Join(h.log, "\n"); !strings.Contains(log, "try 1 of 4: the provider did not apply the reset: HTTP 403: Not now") {
				t.Errorf("log = %s, want the refusal and the try", log)
			}
		})
		at(start, 2*time.Minute)
		h.with(func() {
			if ids := h.codex.requestIDs; len(ids) != 2 || ids[0] == ids[1] || h.codex.used("soon").IsZero() {
				t.Fatalf("request IDs = %q, used = %v, want a second try with a new ID that works", ids, h.codex.used("soon"))
			}
		})
	})
}

// One attempt plus the configured retries, spread evenly so that all of them fit before expiry.
func TestRetriesAreSpreadOverTheLeadTime(t *testing.T) {
	for name, test := range map[string]struct {
		choice settings
		want   []time.Duration // before expiry
	}{
		"default":    {defaults, []time.Duration{120 * time.Second, 90 * time.Second, 60 * time.Second, 30 * time.Second}},
		"no retries": {with(2, 0), []time.Duration{120 * time.Second}},
		"one hour":   {with(60, 1), []time.Duration{time.Hour, 30 * time.Minute}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				expiry := start.Add(5 * time.Hour)
				h := codexHost(&codexCredit{id: "soon", expires: expiry})
				h.codex.usedPercent = 0 // OpenAI declines every attempt
				watchWith(t, h, test.choice)
				at(expiry, time.Hour)
				h.with(func() {
					if len(h.codex.triedAt) != len(test.want) {
						t.Fatalf("attempts = %d, want %d", len(h.codex.triedAt), len(test.want))
					}
					for i, tried := range h.codex.triedAt {
						if left := expiry.Sub(tried); left > test.want[i] || left < test.want[i]-10*time.Second {
							t.Errorf("attempt %d was %v before expiry, want %v", i+1, left, test.want[i])
						}
					}
				})
			})
		})
	}
}

func TestEveryRetryFitsEvenInTheTightestSetting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		expiry := start.Add(time.Hour)
		h := codexHost(&codexCredit{id: "soon", expires: expiry})
		h.codex.usedPercent = 0
		watchWith(t, h, with(1, maxRetries))
		at(expiry, 0)
		h.with(func() {
			if n := len(h.codex.triedAt); n != maxRetries+1 {
				t.Fatalf("attempts = %d, want %d", n, maxRetries+1)
			}
		})
	})
}

// Using two resets back to back would waste the second, because the limits are already clear.
func TestResetsExpiringTogetherAreSpreadOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		expiry := start.Add(5 * time.Hour)
		h := codexHost(&codexCredit{id: "a", expires: expiry}, &codexCredit{id: "b", expires: expiry}, &codexCredit{id: "c", expires: expiry})
		watchWith(t, h, with(60, 3))
		for offset := time.Minute; offset <= 5*time.Hour; offset += time.Minute {
			at(start, offset)
			h.with(func() { h.codex.usedPercent++ })
		}
		h.with(func() {
			for id, want := range map[string]time.Duration{"a": time.Hour, "b": 45 * time.Minute, "c": 30 * time.Minute} {
				if left := expiry.Sub(h.codex.used(id)); left > want || left < want-2*time.Minute {
					t.Errorf("reset %s was used %v before expiry, want %v", id, left, want)
				}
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
			if h.requests != 72 {
				t.Errorf("requests in a day = %d, want 24 for each of 3 accounts", h.requests)
			}
			if len(h.log) != 3 {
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
		h.glm = fakeGLM{host: "api.z.ai", week: start.Add(time.Minute), busy: 1}
		watchWith(t, h, withGLM("api.z.ai"))
		at(start, time.Hour)
		h.with(func() {
			if log := strings.Join(h.log, "\n"); strings.Contains(log, token) || strings.Contains(log, glmKey) || len(h.log) < 8 {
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
		s.start(defaults)
		at(start, 2*time.Minute)
		h.with(func() {
			if h.requests != before {
				t.Fatal("an unrelated settings change read every account again")
			}
		})

		s.start(with(18, 3))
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
		s.start(defaults)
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
		broken.list = func(credential, fetch) ([]reset, error) { panic("bug") }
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
