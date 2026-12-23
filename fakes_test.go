package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	token  = "secret-token"
	glmKey = "secret-glm-key"
)

// fakeHost stands in for CLIProxyAPI. Requests sent through host.http.do reach the
// provider simulators below, which follow the providers' own reset rules.
type fakeHost struct {
	mu          sync.Mutex
	files       []map[string]any
	credentials map[string]map[string]any // by auth index
	codex       fakeCodex
	claude      fakeClaude
	antigravity fakeAntigravity
	glm         fakeGLM

	clockSkew time.Duration            // how far the providers' clock is ahead of ours
	outages   int                      // requests that fail before the provider sees them
	hang      map[string]chan struct{} // requests to a host that block until the channel closes

	requests  int
	cooldowns []string
	log       []string
}

// with gives a test safe access to the simulated state while the plugin is running.
func (h *fakeHost) with(f func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	f()
}

func (h *fakeHost) call(method string, request, result any) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, err := json.Marshal(request)
	if err != nil {
		return err
	}
	var req struct {
		AuthIndex string `json:"auth_index"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return err
	}
	var reply any = struct{}{}
	switch method {
	case "host.auth.list":
		if h.files == nil {
			return errors.New("auth directory is unavailable")
		}
		reply = map[string]any{"files": h.files}
	case "host.auth.get":
		reply = map[string]any{"json": h.credentials[req.AuthIndex]}
	case "host.http.do":
		if reply, err = h.http(raw); err != nil {
			return err
		}
	case "host.routing.reset_cooldown":
		h.cooldowns = append(h.cooldowns, req.AuthIndex)
	case "host.log":
		h.log = append(h.log, req.Message)
	default:
		return errors.New("unsupported host callback " + method)
	}
	encoded, err := json.Marshal(reply)
	if err != nil || result == nil {
		return err
	}
	return json.Unmarshal(encoded, result)
}

func (h *fakeHost) http(raw []byte) (any, error) {
	var req struct {
		Method  string      `json:"method"`
		URL     string      `json:"url"`
		Headers http.Header `json:"headers"`
		Body    []byte      `json:"body"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	h.requests++
	if h.outages > 0 {
		h.outages--
		return nil, errors.New("connection refused")
	}
	for name, stuck := range h.hang {
		if strings.Contains(req.URL, name) {
			h.mu.Unlock()
			<-stuck
			h.mu.Lock()
			return nil, errors.New("cancelled")
		}
	}
	now := time.Now().Add(h.clockSkew)
	status, body, err := h.provider(req.Method, req.URL, req.Headers, req.Body, now)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(body)
	return map[string]any{
		"StatusCode": status,
		"Headers":    map[string][]string{"Date": {now.UTC().Format(http.TimeFormat)}},
		"Body":       encoded,
	}, err
}

func (h *fakeHost) provider(method, url string, headers http.Header, body []byte, now time.Time) (status int, reply any, err error) {
	secret := token
	if strings.Contains(url, "/customer-package-reset/") {
		secret = glmKey
	}
	if headers.Get("Authorization") != "Bearer "+secret {
		return 401, nil, nil
	}
	switch method + " " + url {
	case "GET https://chatgpt.com/backend-api/wham/rate-limit-reset-credits":
		status, reply = h.codex.list(headers)
	case "POST https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume":
		status, reply, err = h.codex.consume(headers, body, now)
	case "GET https://api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1":
		status, reply = h.claude.usage(headers)
	case "GET https://api.anthropic.com/api/oauth/profile":
		status, reply = 200, map[string]any{"account": map[string]any{"uuid": "person"}, "organization": map[string]any{"uuid": "org-1"}}
	case "POST https://api.anthropic.com/api/organizations/org-1/reset_rate_limits":
		status, reply = h.claude.claim(body, now)
	case "POST https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary":
		status, reply = h.antigravity.summary(headers, body)
	case "POST https://daily-cloudcode-pa.googleapis.com/v1internal:claimBankedQuotaReset":
		status, reply = h.antigravity.claim(body, now)
	case "GET https://" + h.glm.host + "/api/biz/customer-package-reset/list?targetType=PERSONAL":
		status, reply = 200, h.glm.list()
	case "POST https://" + h.glm.host + "/api/biz/customer-package-reset/use":
		status, reply = 200, h.glm.use(body, now)
	default:
		status = 404
	}
	return status, reply, err
}

type fakeCodex struct {
	credits     []*codexCredit
	usedPercent int
	loseReplies int  // redemptions that work but whose answer never arrives
	listBreaks  bool // the list stops answering once a credit has been redeemed
	forbidden   int  // redemptions that are turned away with HTTP 403
	renamed     bool // the reply no longer looks the way it used to
	requestIDs  []string
	triedAt     []time.Time
}

type codexCredit struct {
	id         string
	expires    time.Time
	redeemedAt time.Time
}

func (c *fakeCodex) list(headers http.Header) (int, any) {
	if headers.Get("Chatgpt-Account-Id") != "workspace-1" {
		return 403, nil
	}
	credits := []map[string]any{
		{"id": "never-expires", "reset_type": "codex_rate_limits", "status": "available", "expires_at": nil},
		{"id": "other-product", "reset_type": "something_else", "status": "available", "expires_at": "2000-01-01T00:01:00Z"},
	}
	for _, credit := range c.credits {
		status := "available"
		if !credit.redeemedAt.IsZero() {
			if c.listBreaks {
				return 503, nil
			}
			status = "redeemed"
		}
		credits = append(credits, map[string]any{
			"id": credit.id, "reset_type": "codex_rate_limits", "status": status,
			"granted_at": "1999-12-01T00:00:00Z", "expires_at": credit.expires.UTC().Format(time.RFC3339),
		})
	}
	if c.renamed {
		return 200, map[string]any{"items": credits}
	}
	return 200, map[string]any{"credits": credits, "available_count": len(c.credits)}
}

func (c *fakeCodex) consume(headers http.Header, body []byte, now time.Time) (int, any, error) {
	var req struct {
		CreditID  string `json:"credit_id"`
		RequestID string `json:"redeem_request_id"`
	}
	if json.Unmarshal(body, &req) != nil || req.RequestID == "" || headers.Get("Chatgpt-Account-Id") != "workspace-1" {
		return 422, nil, nil
	}
	c.requestIDs = append(c.requestIDs, req.RequestID)
	c.triedAt = append(c.triedAt, now)
	if c.forbidden > 0 {
		c.forbidden--
		return 403, map[string]any{"error": map[string]any{"message": "Not now"}}, nil
	}
	answer := "no_credit"
	for _, credit := range c.credits {
		switch {
		case credit.id != req.CreditID || !now.Before(credit.expires):
		case !credit.redeemedAt.IsZero():
			answer = "already_redeemed"
		case c.usedPercent == 0:
			answer = "nothing_to_reset"
		default:
			answer = "reset"
			credit.redeemedAt, c.usedPercent = now, 0
			if c.loseReplies > 0 {
				c.loseReplies--
				return 0, nil, errors.New("connection reset by peer")
			}
		}
	}
	return 200, map[string]any{"code": answer, "windows_reset": 0}, nil
}

// used reports when a credit was redeemed, or the zero time.
func (c *fakeCodex) used(id string) time.Time {
	for _, credit := range c.credits {
		if credit.id == id {
			return credit.redeemedAt
		}
	}
	return time.Time{}
}

// fakeClaude holds one grant, which can contain several resets.
type fakeClaude struct {
	reply      map[string]any // replaces the normal usage reply
	expires    time.Time
	resetsLeft int
	needsLimit bool // the grant only works once a limit is reached
	atLimit    bool
	usedAt     []time.Time
}

func (c *fakeClaude) usage(headers http.Header) (int, any) {
	if headers.Get("Anthropic-Beta") != "oauth-2025-04-20" || !strings.HasPrefix(headers.Get("User-Agent"), "claude-cli/") {
		return 403, nil
	}
	if c.reply != nil {
		return 200, c.reply
	}
	return 200, map[string]any{"five_hour": map[string]any{"utilization": 12}, "cedar_ember": map[string]any{
		"eligible": true, "at_limit": c.atLimit,
		"grants": []map[string]any{
			{"id": "spent-grant", "resets_total": 1, "resets_left": 0, "ends_at": "2000-01-01T00:01:00Z"},
			{"id": "open-ended", "resets_total": 1, "resets_left": 1, "ends_at": nil},
			{"id": "holiday", "resets_total": 2, "resets_left": c.resetsLeft, "use_requires_limit": c.needsLimit,
				"usable_now": true, "ends_at": c.expires.UTC().Format("2006-01-02T15:04:05.000000-07:00")},
		},
	}}
}

func (c *fakeClaude) claim(body []byte, now time.Time) (int, any) {
	var req map[string]string
	if json.Unmarshal(body, &req) != nil || req["program"] != "cedar_ember" || req["request_id"] == "" {
		return 422, nil
	}
	switch {
	case req["grant_id"] != "holiday" || c.resetsLeft == 0 || !now.Before(c.expires):
		return 200, map[string]any{"result": "unavailable"}
	case c.needsLimit && !c.atLimit:
		return 200, map[string]any{"result": "not_limited"}
	}
	c.resetsLeft--
	c.usedAt = append(c.usedAt, now)
	return 200, map[string]any{"result": "reset", "resets_left": c.resetsLeft}
}

// fakeAntigravity only lets a reset be claimed once 80% of the quota is used.
type fakeAntigravity struct {
	expires     time.Time // of the one banked reset, or zero for none
	usedPercent int
	inBand      bool // report refusals inside an HTTP 200 reply, as Google sometimes does
	usedAt      []time.Time
}

func (g *fakeAntigravity) summary(headers http.Header, body []byte) (int, any) {
	var req map[string]string
	if json.Unmarshal(body, &req) != nil || req["project"] != "project-1" || !strings.HasPrefix(headers.Get("User-Agent"), "antigravity/hub/") {
		return 400, nil
	}
	reply := map[string]any{"groups": []any{map[string]any{"displayName": "Gemini models"}}}
	if !g.expires.IsZero() && len(g.usedAt) == 0 {
		reply["bankedResets"] = []any{
			map[string]any{"resetId": "without-expiry", "claimable": true},
			map[string]any{"resetId": "gemini-reset", "displayLabel": "Gemini quota reset", "remainingCount": 1,
				"expireTime": g.expires.UTC().Format(time.RFC3339Nano), "claimable": g.usedPercent >= 80},
		}
	}
	return 200, reply
}

func (g *fakeAntigravity) claim(body []byte, now time.Time) (int, any) {
	var req map[string]string
	if json.Unmarshal(body, &req) != nil || req["project"] != "project-1" || req["resetId"] != "gemini-reset" || req["requestId"] == "" {
		return 400, nil
	}
	if g.usedPercent < 80 || len(g.usedAt) > 0 || !now.Before(g.expires) {
		refusal := map[string]any{"error": map[string]any{"code": 400, "status": "FAILED_PRECONDITION", "message": "Usage is below\nthe threshold"}}
		if g.inBand {
			return 200, refusal
		}
		return 400, refusal
	}
	g.usedAt, g.usedPercent = append(g.usedAt, now), 0
	return 200, map[string]any{"quotaSummary": map[string]any{"groups": []any{}}}
}

// fakeGLM reports every outcome inside an HTTP 200 reply, and times without a timezone.
type fakeGLM struct {
	host    string
	week    time.Time // expiry of each kind of card, or zero for none
	session time.Time
	busy    int // uses that are turned away
	broken  bool
	used    []string
	usedAt  []time.Time
}

func (g *fakeGLM) list() any {
	if g.broken {
		return map[string]any{"code": 200, "success": true, "data": map[string]any{}}
	}
	card := func(kind string, id int, expires time.Time) []any {
		cards := []any{map[string]any{"recordId": 7, "available": false, "expireTime": "2000-01-01 08:01:00"}}
		if !expires.IsZero() {
			beijing := expires.UTC().Add(8 * time.Hour).Format("2006-01-02 15:04:05")
			cards = append(cards, map[string]any{"recordId": id, "available": !slices.Contains(g.used, kind), "expireTime": beijing})
		}
		return cards
	}
	return map[string]any{"code": 200, "success": true, "data": map[string]any{
		"fiveHourResets": card("FIVE_HOUR", 11, g.session), "weekResets": card("WEEK", 22, g.week)}}
}

func (g *fakeGLM) use(body []byte, now time.Time) any {
	var req struct {
		TargetType, ResetType, RequestID string
		RecordID                         int
	}
	expiry := map[string]time.Time{"FIVE_HOUR 11": g.session, "WEEK 22": g.week}
	if json.Unmarshal(body, &req) != nil || req.TargetType != "PERSONAL" || req.RequestID == "" ||
		!now.Before(expiry[fmt.Sprint(req.ResetType, " ", req.RecordID)]) {
		return map[string]any{"code": 400, "success": false, "msg": "invalid card"}
	}
	if g.busy > 0 {
		g.busy--
		return map[string]any{"code": 500, "success": false, "msg": "please try again later"}
	}
	g.used, g.usedAt = append(g.used, req.ResetType), append(g.usedAt, now)
	return map[string]any{"code": 200, "success": true}
}

// newHost has one account per provider, acct-1 to acct-3, with nothing banked.
func newHost() *fakeHost {
	return &fakeHost{
		files: []map[string]any{
			{"auth_index": "acct-1", "provider": "codex", "path": "/auths/codex.json"},
			{"auth_index": "acct-2", "provider": "claude", "path": "/auths/claude.json"},
			{"auth_index": "acct-3", "provider": "antigravity", "path": "/auths/antigravity.json"},
		},
		credentials: map[string]map[string]any{
			"acct-1": {"access_token": token, "account_id": "workspace-1"},
			"acct-2": {"access_token": token},
			"acct-3": {"access_token": token, "project_id": "project-1"},
		},
		codex: fakeCodex{usedPercent: 40},
	}
}

func codexHost(credits ...*codexCredit) *fakeHost {
	h := newHost()
	h.codex.credits = credits
	return h
}

func claudeHost(expires time.Time) *fakeHost {
	h := newHost()
	h.claude = fakeClaude{expires: expires, resetsLeft: 1}
	return h
}
