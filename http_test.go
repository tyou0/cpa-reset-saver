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
		err := fetchAs(h, "GET", "provider.test/usage", &reply)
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
	err := fetchAs(h, "GET", strings.TrimPrefix(provider.URL, "http://"), &reply)
	if err != nil || !reply.OK || h.requests != 0 {
		t.Fatalf("reply = %+v, error = %v, requests through the host = %d", reply, err, h.requests)
	}
}

func TestBadAccountProxyIsReportedWithoutItsPassword(t *testing.T) {
	for _, proxy := range []string{"http://user:hunter2@bad host/", "ftp://user:hunter2@example.com", "hunter2"} {
		h := newHost()
		h.credentials["acct-1"]["proxy_url"] = proxy
		err := fetchAs(h, "GET", "provider.test/", nil)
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
	err := fetchAs(h, "GET", "provider.test/", nil)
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
	err := fetchAs(h, "POST", "provider.test/", &reply)
	if err == nil || !strings.Contains(err.Error(), "503") || reply.Code != "" {
		t.Fatalf("reply = %+v, error = %v, want only HTTP 503", reply, err)
	}
}

func TestRefusalsAreToldApartFromFailures(t *testing.T) {
	for _, test := range []struct {
		status  int
		body    string
		refused bool
		want    string
	}{
		{400, `{"error": {"code": 400, "message": "Usage is below the threshold", "status": "FAILED_PRECONDITION"}}`, true, "HTTP 400: Usage is below the threshold"},
		{403, `<html>blocked</html>`, true, "HTTP 403"},
		{404, `{"detail": "Not Found"}`, true, "HTTP 404"},
		{500, `{"error": {"message": "internal"}}`, false, "HTTP 500: internal"},
	} {
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(test.status)
			_, _ = w.Write([]byte(test.body))
		}))
		h := newHost()
		h.credentials["acct-1"]["proxy_url"] = proxy.URL
		err := fetchAs(h, "POST", "provider.test/", nil)
		proxy.Close()
		if err == nil || err.Error() != test.want || refused(err) != test.refused {
			t.Errorf("HTTP %d: error = %v, refused = %v, want %q and %v", test.status, err, refused(err), test.want, test.refused)
		}
	}
}

// fetchAs sends a request as the Codex account, over plain HTTP so that a test server can see it.
func fetchAs(h *fakeHost, method, address string, result any) error {
	defer func(original string) { scheme = original }(scheme)
	scheme = "http://"
	s := &saver{host: h.call}
	a := &account{provider: providers["codex"], index: "acct-1"}
	c, err := s.credential(a)
	if err != nil {
		return err
	}
	return s.fetch(context.Background(), a, c, method, address, nil, result)
}
