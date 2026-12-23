package main

import (
	"errors"
	"net/url"
	"time"
)

// Variables only so that the end-to-end test can build the plugin against a local stand-in.
var (
	codexBase  = "https://chatgpt.com"
	claudeBase = "https://api.anthropic.com"
)

// fetch sends an authenticated request for one account and decodes the JSON reply.
type fetch func(method, url string, body, result any) error

// provider is what differs between subscriptions. The endpoints are the ones the providers'
// own apps use. Neither company documents them.
type provider struct {
	headers func(credential) map[string]string
	list    func(fetch) ([]reset, error)
	redeem  func(send fetch, resetID, requestID string) (answer string, err error)
}

var providers = map[string]provider{
	"codex":  {codexHeaders, listCodex, redeemCodex},
	"claude": {claudeHeaders, listClaude, redeemClaude},
}

func codexHeaders(c credential) map[string]string {
	return map[string]string{"User-Agent": "codex-tui/0.149.1", "Chatgpt-Account-Id": c.AccountID}
}

func listCodex(send fetch) ([]reset, error) {
	var reply struct {
		Credits []struct {
			ID      string    `json:"id"`
			Type    string    `json:"reset_type"`
			Status  string    `json:"status"`
			Expires time.Time `json:"expires_at"` // null when the credit never expires
		} `json:"credits"`
	}
	if err := send("GET", codexBase+"/backend-api/wham/rate-limit-reset-credits", nil, &reply); err != nil {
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

func redeemCodex(send fetch, resetID, requestID string) (string, error) {
	var reply struct {
		Code string `json:"code"`
	}
	err := send("POST", codexBase+"/backend-api/wham/rate-limit-reset-credits/consume",
		map[string]string{"credit_id": resetID, "redeem_request_id": requestID}, &reply)
	return reply.Code, err
}

func claudeHeaders(credential) map[string]string {
	// Anthropic only offers resets to recent Claude Code versions.
	return map[string]string{"User-Agent": "claude-cli/2.1.357 (external, cli)", "Anthropic-Beta": "oauth-2025-04-20"}
}

func listClaude(send fetch) ([]reset, error) {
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
	if err := send("GET", claudeBase+"/api/oauth/usage?cedar_ember=1&skip_spend=1", nil, &reply); err != nil {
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

func redeemClaude(send fetch, resetID, requestID string) (string, error) {
	var profile struct {
		Organization struct {
			ID string `json:"uuid"`
		} `json:"organization"`
	}
	if err := send("GET", claudeBase+"/api/oauth/profile", nil, &profile); err != nil {
		return "", err
	}
	if profile.Organization.ID == "" {
		return "", errors.New("the account has no organization")
	}
	var reply struct {
		Result string `json:"result"`
	}
	err := send("POST", claudeBase+"/api/organizations/"+url.PathEscape(profile.Organization.ID)+"/reset_rate_limits",
		map[string]string{"program": "cedar_ember", "grant_id": resetID, "request_id": requestID}, &reply)
	return reply.Result, err
}
