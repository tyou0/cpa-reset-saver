package main

import (
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

// A variable only so that the test inside a real CLIProxyAPI can use plain HTTP to a local stand-in.
var scheme = "https://"

// fetch sends an authenticated request for one account and decodes the JSON reply.
type fetch func(method, url string, body, result any) error

// provider is what differs between subscriptions. The endpoints are the ones the providers'
// own apps use. Neither company documents them.
type provider struct {
	headers func(credential) map[string]string
	list    func(credential, fetch) ([]reset, error)
	redeem  func(c credential, send fetch, resetID, requestID string) (answer string, err error)
}

// providers are the subscriptions CLIProxyAPI signs in to, under the names it uses for them.
var providers = map[string]provider{
	"codex":       {codexHeaders, listCodex, redeemCodex},
	"claude":      {claudeHeaders, listClaude, redeemClaude},
	"antigravity": {antigravityHeaders, listAntigravity, redeemAntigravity},
}

const codexCredits = "chatgpt.com/backend-api/wham/rate-limit-reset-credits"

func codexHeaders(c credential) map[string]string {
	return map[string]string{"User-Agent": "codex-tui/0.149.1", "Chatgpt-Account-Id": c.AccountID}
}

func listCodex(_ credential, send fetch) ([]reset, error) {
	var reply struct {
		Credits []struct {
			ID      string    `json:"id"`
			Type    string    `json:"reset_type"`
			Status  string    `json:"status"`
			Expires time.Time `json:"expires_at"` // null when the credit never expires
		} `json:"credits"`
	}
	if err := send("GET", codexCredits, nil, &reply); err != nil {
		return nil, err
	}
	if reply.Credits == nil { // not the same as an empty list
		return nil, errors.New("the reply has no list of credits, update this plugin")
	}
	var resets []reset
	for _, c := range reply.Credits {
		if c.Type == "codex_rate_limits" && c.Status == "available" && !c.Expires.IsZero() {
			resets = append(resets, reset{c.ID, c.Expires})
		}
	}
	return resets, nil
}

func redeemCodex(_ credential, send fetch, resetID, requestID string) (string, error) {
	var reply struct {
		Code string `json:"code"`
	}
	err := send("POST", codexCredits+"/consume", map[string]string{"credit_id": resetID, "redeem_request_id": requestID}, &reply)
	return reply.Code, err
}

func claudeHeaders(credential) map[string]string {
	// Anthropic only offers resets to recent Claude Code versions.
	return map[string]string{"User-Agent": "claude-cli/2.1.357 (external, cli)", "Anthropic-Beta": "oauth-2025-04-20"}
}

func listClaude(_ credential, send fetch) ([]reset, error) {
	var reply struct {
		Banked struct { // absent when the account is not offered resets
			Eligible bool   `json:"eligible"`
			Reason   string `json:"ineligible_reason"`
			Grants   []struct {
				ID      string    `json:"id"`
				Left    int       `json:"resets_left"`
				Expires time.Time `json:"ends_at"` // null when the grant never expires
			} `json:"grants"`
		} `json:"cedar_ember"`
	}
	if err := send("GET", "api.anthropic.com/api/oauth/usage?cedar_ember=1&skip_spend=1", nil, &reply); err != nil {
		return nil, err
	}
	if reply.Banked.Reason == "cli_version" {
		return nil, errors.New("Anthropic now requires a newer Claude Code version, update this plugin")
	}
	var resets []reset
	for _, g := range reply.Banked.Grants {
		if reply.Banked.Eligible && g.Left > 0 && !g.Expires.IsZero() {
			resets = append(resets, reset{g.ID, g.Expires})
		}
	}
	return resets, nil
}

func redeemClaude(_ credential, send fetch, resetID, requestID string) (string, error) {
	var profile struct {
		Organization struct {
			ID string `json:"uuid"`
		} `json:"organization"`
	}
	if err := send("GET", "api.anthropic.com/api/oauth/profile", nil, &profile); err != nil {
		return "", err
	}
	if profile.Organization.ID == "" {
		return "", errors.New("the account has no organization")
	}
	var reply struct {
		Result string `json:"result"`
	}
	err := send("POST", "api.anthropic.com/api/organizations/"+url.PathEscape(profile.Organization.ID)+"/reset_rate_limits",
		map[string]string{"program": "cedar_ember", "grant_id": resetID, "request_id": requestID}, &reply)
	return reply.Result, err
}

const antigravityAPI = "daily-cloudcode-pa.googleapis.com/v1internal:"

func antigravityHeaders(credential) map[string]string {
	return map[string]string{"User-Agent": "antigravity/hub/2.40.0 (aidev_client; os_type=darwin; arch=arm64)"}
}

func listAntigravity(c credential, send fetch) ([]reset, error) {
	var reply struct {
		Banked []struct { // absent when nothing is banked
			ID      string    `json:"resetId"`
			Expires time.Time `json:"expireTime"`
		} `json:"bankedResets"`
	}
	if err := send("POST", antigravityAPI+"retrieveUserQuotaSummary", map[string]string{"project": c.ProjectID}, &reply); err != nil {
		return nil, err
	}
	var resets []reset
	for _, b := range reply.Banked {
		if !b.Expires.IsZero() {
			resets = append(resets, reset{b.ID, b.Expires})
		}
	}
	return resets, nil
}

func redeemAntigravity(c credential, send fetch, resetID, requestID string) (string, error) {
	var reply struct {
		Error *struct { // Google can report a refusal inside a successful reply
			Message string `json:"message"`
		} `json:"error"`
	}
	err := send("POST", antigravityAPI+"claimBankedQuotaReset",
		map[string]string{"project": c.ProjectID, "resetId": resetID, "requestId": requestID}, &reply)
	if err == nil && reply.Error != nil {
		return "refused: " + reply.Error.Message, nil
	}
	return "reset", err
}

// glm is the GLM Coding Plan. Its reset cards come with a plain API key, which CLIProxyAPI
// does not share with plugins, so the keys are a setting.
var glm = provider{glmHeaders, listGLM, redeemGLM}

const glmCards = "/api/biz/customer-package-reset/"

var beijing = time.FixedZone("UTC+8", 8*60*60)

type glmCard struct {
	ID        json.Number `json:"recordId"`
	Available bool        `json:"available"`
	Expires   string      `json:"expireTime"` // Beijing time, without saying so
}

func glmHeaders(credential) map[string]string { return nil }

func listGLM(c credential, send fetch) ([]reset, error) {
	var reply struct {
		Success bool   `json:"success"` // failures come as HTTP 200 as well
		Message string `json:"msg"`
		Data    struct {
			Session []glmCard `json:"fiveHourResets"`
			Week    []glmCard `json:"weekResets"`
		} `json:"data"`
	}
	if err := send("GET", c.Host+glmCards+"list?targetType=PERSONAL", nil, &reply); err != nil {
		return nil, err
	}
	if !reply.Success {
		return nil, errors.New("refused: " + reply.Message)
	}
	if reply.Data.Session == nil || reply.Data.Week == nil { // not the same as empty lists
		return nil, errors.New("the reply has no lists of cards, update this plugin")
	}
	var resets []reset
	for _, group := range []struct {
		kind  string
		cards []glmCard
	}{{"FIVE_HOUR", reply.Data.Session}, {"WEEK", reply.Data.Week}} {
		for _, card := range group.cards {
			if !card.Available {
				continue
			}
			expires, err := time.ParseInLocation(time.DateTime, card.Expires, beijing)
			if err != nil {
				return nil, err
			}
			resets = append(resets, reset{group.kind + " " + card.ID.String(), expires})
		}
	}
	return resets, nil
}

func redeemGLM(c credential, send fetch, resetID, requestID string) (string, error) {
	kind, card, _ := strings.Cut(resetID, " ")
	var reply struct {
		Success bool   `json:"success"`
		Message string `json:"msg"`
	}
	err := send("POST", c.Host+glmCards+"use", map[string]any{
		"targetType": "PERSONAL", "resetType": kind, "recordId": json.Number(card), "requestId": requestID}, &reply)
	if err == nil && !reply.Success {
		return reply.Message, nil
	}
	return "reset", err
}
