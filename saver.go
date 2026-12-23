package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	sweepEvery = 5 * time.Second
	pollEvery  = time.Hour // resets last for days, and Anthropic throttles frequent usage reads
	retryEvery = 10 * time.Minute

	maxChecks = 8 // accounts read at the same time
)

// saver watches the accounts CLIProxyAPI knows and uses their banked resets before they expire.
type saver struct {
	host func(method string, request, result any) error // a CLIProxyAPI callback: JSON in, JSON out

	mu     sync.Mutex
	choice settings
	cancel context.CancelFunc // nil while stopped
}

// reset is one banked reset that its provider still offers.
type reset struct {
	id      string
	expires time.Time
}

type account struct {
	provider provider
	label    string            // how the log refers to it
	index    string            // where CLIProxyAPI keeps its credential, or empty
	own      credential        // used when it is not one of CLIProxyAPI's accounts
	resets   []reset           // the last list the provider returned, soonest expiry first
	tries    map[string]int    // how often each reset had its turn, by reset ID
	claims   map[string]string // request IDs of claims that got no clear answer, by reset ID
	skew     time.Duration     // how far the provider's clock is ahead of ours
	next     time.Time         // when to look at the account again
	status   string            // the last status logged
}

// left is the time until a reset expires on the provider's clock. Two minutes is a small
// margin, and container clocks can drift by more than that after the machine sleeps.
func (a *account) left(r reset) time.Duration {
	return r.expires.Sub(wallClock().Add(a.skew))
}

// start begins watching. CLIProxyAPI calls it again whenever anything in its configuration
// changes, so unchanged settings leave the running loop alone.
func (s *saver) start(choice settings) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		if reflect.DeepEqual(s.choice, choice) {
			return
		}
		s.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.choice, s.cancel = choice, cancel
	go s.run(ctx, choice)
}

func (s *saver) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

func (s *saver) run(ctx context.Context, choice settings) {
	accounts := map[string]*account{}
	lastProblem := ""
	ticker := time.NewTicker(sweepEvery)
	defer ticker.Stop()
	for {
		problem := ""
		if err := s.sweep(ctx, accounts, choice); err != nil {
			problem = "could not list accounts: " + err.Error()
		}
		if problem != "" && problem != lastProblem {
			s.log("warn", problem)
		}
		lastProblem = problem
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sweep checks every account that is due, several at a time so that a slow one does not hold
// up the rest.
func (s *saver) sweep(ctx context.Context, known map[string]*account, choice settings) error {
	accounts, err := s.signedIn()
	for i, key := range choice.GLMKeys {
		accounts = append(accounts, account{provider: glm, label: fmt.Sprint("glm key ", i+1), own: credential{AccessToken: key, Host: choice.GLMHost}})
	}
	var checks sync.WaitGroup
	slots := make(chan struct{}, maxChecks)
	for _, found := range accounts {
		a := known[found.label]
		if a == nil {
			a = &found
			a.tries, a.claims = map[string]int{}, map[string]string{}
			known[a.label] = a
		}
		if wallClock().Before(a.next) {
			continue
		}
		checks.Go(func() {
			slots <- struct{}{}
			defer func() {
				<-slots
				if bug := recover(); bug != nil { // otherwise it would end the whole proxy process
					a.next = wallClock().Add(retryEvery)
					s.logAccount(a, "error", fmt.Sprint("internal error: ", bug))
				}
			}()
			s.check(ctx, a, choice)
		})
	}
	checks.Wait()
	return err
}

// signedIn lists the enabled subscription accounts in CLIProxyAPI.
func (s *saver) signedIn() ([]account, error) {
	var list struct {
		Files []struct {
			AuthIndex string `json:"auth_index"`
			Provider  string `json:"provider"`
			Path      string `json:"path"` // empty for API keys, which have no banked resets
			Disabled  bool   `json:"disabled"`
		} `json:"files"`
	}
	err := s.host("host.auth.list", struct{}{}, &list)
	var accounts []account
	for _, file := range list.Files {
		if p, supported := providers[file.Provider]; supported && file.AuthIndex != "" && file.Path != "" && !file.Disabled {
			accounts = append(accounts, account{provider: p, label: file.Provider + " account " + file.AuthIndex, index: file.AuthIndex})
		}
	}
	return accounts, err
}

// check reads an account's banked resets, uses one that is about to expire and
// decides when to look again.
func (s *saver) check(ctx context.Context, a *account, choice settings) {
	wait := pollEvery
	var resets []reset
	c, err := s.credential(a)
	send := func(method, address string, body, result any) error {
		return s.fetch(ctx, a, c, method, address, body, result)
	}
	if err == nil {
		resets, err = a.provider.list(c, send)
	}
	level, status := "info", "no banked resets"
	if err != nil {
		// Keep the previous list. A claim names one exact reset, so acting on an old list is safe.
		wait = retryEvery
		level, status = "warn", "could not read banked resets: "+err.Error()
	} else {
		slices.SortStableFunc(resets, func(x, y reset) int { return x.expires.Compare(y.expires) })
		a.resets = resets
		if len(resets) > 0 {
			status = fmt.Sprintf("next banked reset expires %s, to be used %d min before",
				resets[0].expires.Local().Format("2006-01-02 15:04 MST"), choice.Minutes)
		}
	}
	if status != a.status {
		a.status = status
		s.logAccount(a, level, status)
	}

	used := ""
	for _, r := range a.resets {
		if left := a.left(r); left <= 0 || left > choice.due(a.tries[r.id]) || ctx.Err() != nil {
			continue
		}
		a.tries[r.id]++
		if used == "" && s.claim(a, r, fmt.Sprintf("try %d of %d", a.tries[r.id], choice.Retries+1), c, send) {
			used = r.id // others that are due wait for their next turn: the limits are clear now
		}
	}
	for _, r := range a.resets {
		if left := a.left(r); left > 0 {
			wait = min(wait, left-choice.due(a.tries[r.id]))
		}
	}
	a.resets = slices.DeleteFunc(a.resets, func(r reset) bool { return r.id == used })
	a.next = wallClock().Add(wait)
}

// claim asks the provider to apply one reset and reports whether that reset is now used.
func (s *saver) claim(a *account, r reset, try string, c credential, send fetch) bool {
	if a.claims[r.id] == "" {
		a.claims[r.id] = newUUID()
	}
	answer, err := a.provider.redeem(c, send, r.id, a.claims[r.id])
	if refused(err) {
		answer, err = err.Error(), nil
	}
	switch {
	case err != nil:
		// The reset may have been applied anyway, so a retry repeats the same request ID.
		s.logAccount(a, "warn", try+": no clear answer when using a reset: "+err.Error())
	case slices.Contains([]string{"reset", "already_redeemed", "already_used"}, answer):
		delete(a.claims, r.id)
		s.logAccount(a, "info", "used a banked reset that was about to expire")
	default:
		delete(a.claims, r.id)
		s.logAccount(a, "warn", try+": the provider did not apply the reset: "+answer)
		return false
	}
	if a.index == "" {
		return err == nil
	}
	// Routing would otherwise skip the account until its old limit runs out.
	if err := s.host("host.routing.reset_cooldown", map[string]string{"auth_index": a.index}, nil); err != nil {
		s.logAccount(a, "warn", "could not clear the proxy's cooldown: "+err.Error())
	}
	return err == nil
}

func (s *saver) logAccount(a *account, level, message string) {
	s.log(level, a.label+": "+message)
}

func (s *saver) log(level, message string) {
	line := strings.Join(strings.Fields(message), " ") // provider text must not start new log lines
	_ = s.host("host.log", map[string]string{"level": level, "message": "reset-saver: " + line}, nil)
}

// wallClock drops Go's monotonic reading, which stands still while a laptop sleeps.
func wallClock() time.Time { return time.Now().Round(0) }

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never returns an error
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
