package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const requestTimeout = 20 * time.Second

// credential is the part of a CLIProxyAPI credential file the plugin needs.
type credential struct {
	AccessToken    string `json:"access_token"`
	AccountID      string `json:"account_id"` // Codex
	ProjectID      string `json:"project_id"` // Antigravity
	ProxyURL       string `json:"proxy_url"`
	LegacyProxyURL string `json:"proxy-url"`
	Host           string `json:"-"` // GLM, from the settings
}

type httpRequest struct {
	Method  string      `json:"method"`
	URL     string      `json:"url"`
	Headers http.Header `json:"headers"`
	Body    []byte      `json:"body,omitempty"`
}

type httpResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

// credential returns an account's current credential. It asks CLIProxyAPI every time, because
// tokens are refreshed in the background.
func (s *saver) credential(a *account) (credential, error) {
	if a.index == "" {
		return a.own, nil
	}
	var file struct {
		JSON credential `json:"json"`
	}
	err := s.host("host.auth.get", map[string]string{"auth_index": a.index}, &file)
	return file.JSON, err
}

// fetch sends one authenticated request for an account and decodes the JSON reply.
func (s *saver) fetch(ctx context.Context, a *account, c credential, method, address string, body, result any) error {
	if c.AccessToken == "" {
		return errors.New("the credential has no access token")
	}
	request := httpRequest{Method: method, URL: scheme + address, Headers: http.Header{}}
	request.Headers.Set("Authorization", "Bearer "+c.AccessToken)
	request.Headers.Set("Content-Type", "application/json")
	for name, value := range a.provider.headers(c) {
		request.Headers.Set(name, value)
	}
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		request.Body = raw
	}

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var response httpResponse
	var err error
	if proxy := strings.TrimSpace(cmp.Or(c.ProxyURL, c.LegacyProxyURL)); proxy != "" {
		response, err = sendVia(ctx, proxy, request)
	} else {
		response, err = s.send(ctx, request)
	}
	if err != nil {
		return err
	}
	if date, err := http.ParseTime(response.Headers.Get("Date")); err == nil {
		a.skew = date.Sub(wallClock())
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return statusError(response)
	}
	return json.Unmarshal(response.Body, result)
}

// statusError is a reply with an HTTP status other than success.
type statusError httpResponse

func (e statusError) Error() string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(e.Body, &body) != nil || body.Error.Message == "" {
		return fmt.Sprintf("HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("HTTP %d: %.200s", e.StatusCode, body.Error.Message)
}

// refused reports whether the provider turned a request down, so that it certainly had no effect.
func refused(err error) bool {
	var status statusError
	return errors.As(err, &status) && status.StatusCode < 500
}

// send goes through CLIProxyAPI so that its global proxy setting applies. That callback has
// no timeout of its own, so a stuck request is left behind rather than waited for.
func (s *saver) send(ctx context.Context, request httpRequest) (httpResponse, error) {
	type outcome struct {
		response httpResponse
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		var o outcome
		o.err = s.host("host.http.do", request, &o.response)
		done <- o
	}()
	select {
	case o := <-done:
		return o.response, o.err
	case <-ctx.Done():
		return httpResponse{}, ctx.Err()
	}
}

// sendVia is for accounts with a proxy of their own, which the host callback does not know about.
func sendVia(ctx context.Context, proxy string, request httpRequest) (httpResponse, error) {
	transport := &http.Transport{DisableKeepAlives: true}
	if !strings.EqualFold(proxy, "direct") && !strings.EqualFold(proxy, "none") {
		address, err := url.Parse(proxy)
		if err != nil || address.Host == "" || !slices.Contains([]string{"http", "https", "socks5", "socks5h"}, address.Scheme) {
			return httpResponse{}, errors.New("the account's proxy_url is not valid") // it can hold a password, so do not quote it
		}
		transport.Proxy = http.ProxyURL(address)
	}
	outgoing, err := http.NewRequestWithContext(ctx, request.Method, request.URL, bytes.NewReader(request.Body))
	if err != nil {
		return httpResponse{}, err
	}
	outgoing.Header = request.Headers
	client := http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	reply, err := client.Do(outgoing)
	if err != nil {
		return httpResponse{}, err
	}
	defer reply.Body.Close()
	body, err := io.ReadAll(io.LimitReader(reply.Body, 4<<20))
	return httpResponse{reply.StatusCode, reply.Header, body}, err
}
