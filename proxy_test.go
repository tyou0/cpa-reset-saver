package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests load the compiled plugin into a real CLIProxyAPI process with made-up accounts.
// Run them with CPA_BIN=/path/to/cli-proxy-api.

// TestInsideCLIProxyAPI covers the whole path. Both proxies below answer as the providers
// and refuse everything else, so nothing leaves the machine.
func TestInsideCLIProxyAPI(t *testing.T) {
	cpa := newCPA(t)
	build := exec.Command("go", "build", "-buildvcs=false", "-buildmode=c-shared", "-o", cpa.library(),
		"-ldflags", "-X main.version=9.9.9 -X main.scheme=http://", ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	now := time.Now()
	h := codexHost(
		&codexCredit{id: "soon", expires: now.Add(100 * time.Second)},
		&codexCredit{id: "tomorrow", expires: now.Add(24 * time.Hour)},
		&codexCredit{id: "next-month", expires: now.Add(30 * 24 * time.Hour)},
	)
	h.claude = fakeClaude{expires: now.Add(100 * time.Second), resetsLeft: 1}
	h.antigravity = fakeAntigravity{expires: now.Add(100 * time.Second), usedPercent: 90}
	h.glm = fakeGLM{host: "api.z.ai", week: now.Add(100 * time.Second)}
	globalProxy, globalHosts := standIn(t, h)
	accountProxy, accountHosts := standIn(t, h)
	later := now.Add(240 * time.Hour).Format(time.RFC3339)
	cpa.write("auths/codex-test.json", map[string]any{"type": "codex", "access_token": token, "account_id": "workspace-1",
		"email": "codex@example.com", "expired": later, "last_refresh": now.Format(time.RFC3339)})
	cpa.write("auths/claude-test.json", map[string]any{"type": "claude", "access_token": token, "proxy_url": accountProxy,
		"email": "claude@example.com", "expired": later, "last_refresh": now.Format(time.RFC3339)})
	cpa.write("auths/antigravity-test.json", map[string]any{"type": "antigravity", "access_token": token, "project_id": "project-1",
		"email": "antigravity@example.com", "expired": later, "last_refresh": now.Format(time.RFC3339)})
	cpa.start(globalProxy, map[string]any{"enabled": true, "glm_api_keys": []string{glmKey}})

	cpa.waitFor("the expiring Codex reset to be used", h, func() bool { return !h.codex.used("soon").IsZero() })
	cpa.waitFor("the expiring Claude reset to be used", h, func() bool { return len(h.claude.usedAt) == 1 })
	cpa.waitFor("the expiring Antigravity reset to be used", h, func() bool { return len(h.antigravity.usedAt) == 1 })
	cpa.waitFor("the expiring GLM card to be used", h, func() bool { return len(h.glm.used) == 1 })
	h.with(func() {
		if !h.codex.used("tomorrow").IsZero() || !h.codex.used("next-month").IsZero() {
			t.Fatal("used a reset that was not about to expire")
		}
		h.codex.usedPercent = 25
	})
	if hosts := globalHosts(); hosts != "api.z.ai chatgpt.com daily-cloudcode-pa.googleapis.com" {
		t.Errorf("the global proxy carried requests for %q, want everything but Claude", hosts)
	}
	if hosts := accountHosts(); hosts != "api.anthropic.com" {
		t.Errorf("the Claude account's own proxy carried requests for %q, want only Claude", hosts)
	}
	if plugin := cpa.plugin(); !plugin.Registered || !plugin.Enabled || plugin.Metadata.Version != "9.9.9" || len(plugin.Fields) != 4 {
		t.Errorf("plugin listing = %+v", plugin)
	}

	// Changing the setting applies without a restart.
	cpa.manage("PATCH", "/reset-saver/config", map[string]any{"minutes_before_expiry": 2880})
	cpa.waitFor("the longer lead time to reach tomorrow's reset", h, func() bool { return !h.codex.used("tomorrow").IsZero() })

	cpa.manage("PATCH", "/reset-saver/config", map[string]any{"minutes_before_expiry": 0})
	cpa.waitFor("the unusable setting to be reported", nil, func() bool {
		return strings.Contains(cpa.log.String(), "reset-saver: using the default instead: minutes_before_expiry must be 1 to 2880")
	})

	// Switching the plugin off and on again reads the accounts afresh.
	cpa.manage("PATCH", "/reset-saver/enabled", map[string]any{"enabled": false})
	time.Sleep(time.Second)
	var before int
	h.with(func() { before = h.requests })
	cpa.manage("PATCH", "/reset-saver/enabled", map[string]any{"enabled": true})
	cpa.waitFor("accounts to be read again", h, func() bool { return h.requests > before })
	h.with(func() {
		if !h.codex.used("next-month").IsZero() {
			t.Error("used next month's reset")
		}
	})
	if log := cpa.log.String(); strings.Contains(log, token) || strings.Contains(log, glmKey) || !strings.Contains(log, "used a banked reset that was about to expire") {
		t.Error("the proxy log must report the reset and never a token or key")
	}
}

// TestReleaseBuildLoads checks the library that users download, named by CPA_PLUGIN.
func TestReleaseBuildLoads(t *testing.T) {
	library := os.Getenv("CPA_PLUGIN")
	if library == "" {
		t.Skip("CPA_PLUGIN is not set")
	}
	cpa := newCPA(t)
	content, err := os.ReadFile(library)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cpa.library(), content, 0o700); err != nil {
		t.Fatal(err)
	}
	cpa.start("", map[string]any{"enabled": true})
	cpa.waitFor("the plugin to register", nil, func() bool { return cpa.plugin().Registered })
	if version := cpa.plugin().Metadata.Version; version != os.Getenv("CPA_PLUGIN_VERSION") {
		t.Errorf("version = %q, want %q", version, os.Getenv("CPA_PLUGIN_VERSION"))
	}
}

// cpaProcess is a CLIProxyAPI installation in a temporary folder.
type cpaProcess struct {
	t      *testing.T
	dir    string
	port   int
	log    lockedBuffer
	exited chan struct{}
}

func newCPA(t *testing.T) *cpaProcess {
	if os.Getenv("CPA_BIN") == "" {
		t.Skip("CPA_BIN is not set")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	c := &cpaProcess{t: t, dir: t.TempDir(), port: listener.Addr().(*net.TCPAddr).Port, exited: make(chan struct{})}
	for _, dir := range []string{filepath.Dir(c.library()), filepath.Join(c.dir, "auths")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

func (c *cpaProcess) library() string {
	extension := map[string]string{"windows": ".dll", "darwin": ".dylib", "linux": ".so"}[runtime.GOOS]
	return filepath.Join(c.dir, "plugins", runtime.GOOS, runtime.GOARCH, "reset-saver"+extension)
}

func (c *cpaProcess) write(name string, content any) {
	raw, err := json.Marshal(content)
	if err == nil {
		err = os.WriteFile(filepath.Join(c.dir, name), raw, 0o600)
	}
	if err != nil {
		c.t.Fatal(err)
	}
}

func (c *cpaProcess) start(globalProxy string, plugin map[string]any) {
	c.write("config.yaml", map[string]any{ // JSON is valid YAML
		"server":     map[string]any{"host": "127.0.0.1", "port": c.port},
		"management": map[string]any{"disable-control-panel": true},
		"requests":   map[string]any{"proxy-url": globalProxy},
		"oauth":      map[string]any{"auth-dir": filepath.Join(c.dir, "auths")},
		"plugins": map[string]any{"enabled": true, "dir": filepath.Join(c.dir, "plugins"),
			"configs": map[string]any{"reset-saver": plugin}},
	})
	process := exec.Command(os.Getenv("CPA_BIN"), "-config", filepath.Join(c.dir, "config.yaml"), "-local-model")
	process.Dir = c.dir
	process.Env = append(os.Environ(), "MANAGEMENT_PASSWORD=test-key", "HOME="+c.dir, "USERPROFILE="+c.dir)
	process.Stdout, process.Stderr = &c.log, &c.log
	if err := process.Start(); err != nil {
		c.t.Fatal(err)
	}
	go func() { _ = process.Wait(); close(c.exited) }()
	c.t.Cleanup(func() {
		_ = process.Process.Kill()
		<-c.exited
		for line := range strings.Lines(c.log.String()) {
			if c.t.Failed() || strings.Contains(line, "reset-saver: ") {
				c.t.Log(strings.TrimSpace(line))
			}
		}
	})
}

// waitFor polls a condition, holding the simulator's lock when there is one.
func (c *cpaProcess) waitFor(what string, h *fakeHost, done func() bool) {
	c.t.Helper()
	for deadline := time.Now().Add(45 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		select {
		case <-c.exited:
			c.t.Fatalf("CLIProxyAPI exited while waiting for %s", what)
		default:
		}
		ok := false
		if h == nil {
			ok = done()
		} else {
			h.with(func() { ok = done() })
		}
		if ok {
			return
		}
	}
	c.t.Fatalf("timed out waiting for %s", what)
}

type pluginStatus struct {
	ID         string `json:"id"`
	Registered bool   `json:"registered"`
	Enabled    bool   `json:"effective_enabled"`
	Metadata   struct {
		Version string `json:"version"`
	} `json:"metadata"`
	Fields []any `json:"config_fields"`
}

func (c *cpaProcess) plugin() pluginStatus {
	var list struct {
		Plugins []pluginStatus `json:"plugins"`
	}
	_ = json.Unmarshal(c.manage("GET", "", nil), &list)
	for _, plugin := range list.Plugins {
		if plugin.ID == "reset-saver" {
			return plugin
		}
	}
	return pluginStatus{}
}

// manage calls the plugin management API. It returns nothing while the server is starting.
func (c *cpaProcess) manage(method, path string, body any) []byte {
	raw, _ := json.Marshal(body)
	request, err := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d/v0/management/plugins%s", c.port, path), bytes.NewReader(raw))
	if err != nil {
		c.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer test-key")
	request.Header.Set("Content-Type", "application/json")
	reply, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil
	}
	defer reply.Body.Close()
	text, _ := io.ReadAll(reply.Body)
	if reply.StatusCode != http.StatusOK {
		c.t.Fatalf("%s %s: HTTP %d %s", method, path, reply.StatusCode, text)
	}
	return text
}

// standIn is an HTTP proxy that answers as the providers and refuses everything else. The
// plugin under test speaks plain HTTP, so CLIProxyAPI's own HTTPS traffic is never answered.
// The returned function lists the providers it was asked for.
func standIn(t *testing.T, h *fakeHost) (string, func() string) {
	hosts := map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Scheme != "http" {
			http.Error(w, "no network in this test", http.StatusForbidden)
			return
		}
		body, _ := io.ReadAll(r.Body)
		h.with(func() {
			h.requests++
			hosts[r.URL.Host] = true
			status, reply, err := h.provider(r.Method, strings.Replace(r.URL.String(), "http://", "https://", 1), r.Header, body, time.Now())
			if err != nil {
				status = http.StatusBadGateway
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(reply)
		})
	}))
	t.Cleanup(server.Close)
	return server.URL, func() (names string) {
		h.with(func() { names = strings.Join(slices.Sorted(maps.Keys(hosts)), " ") })
		return names
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
