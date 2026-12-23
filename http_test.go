package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// An account with its own proxy_url must never be contacted from another address. The host
// callback only knows the global proxy, so these requests have to bypass it.
func TestAccountProxyIsRespected(t *testing.T) {
	var asked, authorization string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked, authorization = r.Method+" "+r.URL.String(), r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok": true}`))
	}))
	defer proxy.Close()

	for _, key := range []string{"proxy_url", "proxy-url"} { // CLIProxyAPI still accepts the older spelling
		h := newHost()
		h.credentials["acct-1"][key] = proxy.URL
		var reply struct{ OK bool }
		err := (&saver{host: h.call}).fetch(context.Background(), codexAccount(), "GET", "http://provider.test/usage", nil, &reply)
		if err != nil || !reply.OK {
			t.Fatalf("%s: reply = %+v, error = %v", key, reply, err)
		}
		if asked != "GET http://provider.test/usage" || authorization != "Bearer "+token {
			t.Fatalf("%s: the account's proxy was asked for %q", key, asked)
		}
		if h.requests != 0 {
			t.Fatalf("%s: the request also went through the global route", key)
		}
	}
}

func TestDirectAccountSkipsEveryProxy(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok": true}`))
	}))
	defer provider.Close()
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	h := newHost()
	h.credentials["acct-1"]["proxy_url"] = " Direct "
	var reply struct{ OK bool }
	err := (&saver{host: h.call}).fetch(context.Background(), codexAccount(), "GET", provider.URL, nil, &reply)
	if err != nil || !reply.OK || h.requests != 0 {
		t.Fatalf("reply = %+v, error = %v, requests through the host = %d", reply, err, h.requests)
	}
}

func TestBadAccountProxyIsReportedWithoutItsPassword(t *testing.T) {
	for _, proxy := range []string{"http://user:hunter2@bad host/", "ftp://user:hunter2@example.com", "hunter2"} {
		h := newHost()
		h.credentials["acct-1"]["proxy_url"] = proxy
		err := (&saver{host: h.call}).fetch(context.Background(), codexAccount(), "GET", "http://provider.test/", nil, nil)
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("proxy %q: error = %v, want one that hides the password", proxy, err)
		}
		if h.requests != 0 {
			t.Errorf("proxy %q: fell back to the global route", proxy)
		}
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var visited int
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		visited++
		http.Redirect(w, r, "http://elsewhere.test/", http.StatusFound)
	}))
	defer proxy.Close()
	h := newHost()
	h.credentials["acct-1"]["proxy_url"] = proxy.URL
	err := (&saver{host: h.call}).fetch(context.Background(), codexAccount(), "GET", "http://provider.test/", nil, nil)
	if err == nil || visited != 1 {
		t.Fatalf("error = %v after %d requests, want an error after 1", err, visited)
	}
}

func TestErrorStatusIsNotTakenForAnAnswer(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code": "reset"}`))
	}))
	defer proxy.Close()
	h := newHost()
	h.credentials["acct-1"]["proxy_url"] = proxy.URL
	var reply struct{ Code string }
	err := (&saver{host: h.call}).fetch(context.Background(), codexAccount(), "POST", "http://provider.test/", nil, &reply)
	if err == nil || !strings.Contains(err.Error(), "503") || reply.Code != "" {
		t.Fatalf("reply = %+v, error = %v, want only HTTP 503", reply, err)
	}
}

func codexAccount() *account {
	return &account{provider: providers["codex"], index: "acct-1"}
}
