package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"sync"
	"time"
)

const (
	sweepEvery = 10 * time.Second
	pollEvery  = time.Hour // resets last for days, and Anthropic throttles frequent usage reads
	retryEvery = 10 * time.Minute
	minRetry   = 15 * time.Second

	maxChecks = 8 // accounts read at the same time
)

// saver watches the accounts CLIProxyAPI knows and uses their banked resets before they expire.
type saver struct {
	host func(method string, request, result any) error // a CLIProxyAPI callback: JSON in, JSON out

	mu     sync.Mutex
	lead   time.Duration
	cancel context.CancelFunc // nil while stopped
}

// reset is one banked reset that its provider still offers.
type reset struct {
	id      string
	expires time.Time
}

type account struct {
	provider provider
	index    string
	label    string            // how the log refers to it
	resets   []reset           // the last list the provider returned, soonest expiry first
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

// start begins watching, using each reset once less than lead remains. CLIProxyAPI calls it
// again whenever any setting changes, so an unchanged lead leaves the running loop alone.
func (s *saver) start(lead time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		if s.lead == lead {
			return
		}
		s.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.lead, s.cancel = lead, cancel
	go s.run(ctx, lead)
}

func (s *saver) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
}

func (s *saver) run(ctx context.Context, lead time.Duration) {
	accounts := map[string]*account{}
	lastProblem := ""
	ticker := time.NewTicker(sweepEvery)
	defer ticker.Stop()
	for {
		problem := ""
		if err := s.sweep(ctx, accounts, lead); err != nil {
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
func (s *saver) sweep(ctx context.Context, accounts map[string]*account, lead time.Duration) error {
	var list struct {
		Files []struct {
			AuthIndex string `json:"auth_index"`
			Provider  string `json:"provider"`
			Path      string `json:"path"` // empty for API keys, which have no banked resets
			Disabled  bool   `json:"disabled"`
		} `json:"files"`
	}
	if err := s.host("host.auth.list", struct{}{}, &list); err != nil {
		return err
	}
	var checks sync.WaitGroup
	slots := make(chan struct{}, maxChecks)
	for _, file := range list.Files {
		p, supported := providers[file.Provider]
		if !supported || file.AuthIndex == "" || file.Path == "" || file.Disabled {
			continue
		}
		a := accounts[file.AuthIndex]
		if a == nil {
			a = &account{
				provider: p,
				index:    file.AuthIndex,
				label:    file.Provider + " account " + file.AuthIndex,
				claims:   map[string]string{},
			}
			accounts[file.AuthIndex] = a
		}
		if !wallClock().Before(a.next) {
			checks.Go(func() {
				slots <- struct{}{}
				defer func() {
					<-slots
					if bug := recover(); bug != nil { // otherwise it would end the whole proxy process
						a.next = wallClock().Add(retryEvery)
						s.logAccount(a, "error", fmt.Sprint("internal error: ", bug))
					}
				}()
				s.check(ctx, a, lead)
			})
		}
	}
	checks.Wait()
	return nil
}

// check reads an account's banked resets, uses one that is about to expire and
// decides when to look again.
func (s *saver) check(ctx context.Context, a *account, lead time.Duration) {
	send := func(method, url string, body, result any) error { return s.fetch(ctx, a, method, url, body, result) }
	wait := pollEvery

	level, status := "info", "no banked resets"
	resets, err := a.provider.list(send)
	if err != nil {
		// Keep the previous list. A claim names one exact reset, so acting on an old list is safe.
		wait = retryEvery
		level, status = "warn", "could not read banked resets: "+err.Error()
	} else {
		slices.SortFunc(resets, func(x, y reset) int { return x.expires.Compare(y.expires) })
		a.resets = resets
		if len(resets) > 0 {
			status = fmt.Sprintf("next banked reset expires %s, to be used %d min before",
				resets[0].expires.Local().Format("2006-01-02 15:04 MST"), int(lead.Minutes()))
		}
	}
	if status != a.status {
		a.status = status
		s.logAccount(a, level, status)
	}

	used := ""
	for _, r := range a.resets {
		if left := a.left(r); left > 0 && left <= lead && ctx.Err() == nil && s.claim(a, r, send) {
			used = r.id
			break // the limits are clear now, so another reset would be wasted
		}
	}
	for _, r := range a.resets {
		if left := a.left(r); left > lead {
			wait = min(wait, left-lead)
		} else if left > 0 {
			wait = min(wait, max(left/2, minRetry))
		}
	}
	a.resets = slices.DeleteFunc(a.resets, func(r reset) bool { return r.id == used })
	a.next = wallClock().Add(wait)
}

// claim asks the provider to apply one reset and reports whether that reset is now used.
func (s *saver) claim(a *account, r reset, send fetch) bool {
	if a.claims[r.id] == "" {
		a.claims[r.id] = newUUID()
	}
	answer, err := a.provider.redeem(send, r.id, a.claims[r.id])
	if err != nil {
		// The reset may have been applied anyway, so a retry repeats the same request ID.
		s.logAccount(a, "warn", "no clear answer when using a reset: "+err.Error())
	} else {
		delete(a.claims, r.id)
		if !slices.Contains([]string{"reset", "already_redeemed", "already_used"}, answer) {
			s.logAccount(a, "warn", fmt.Sprintf("the provider did not apply the reset: %q", answer))
			return false
		}
		s.logAccount(a, "info", "used a banked reset that was about to expire")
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
	_ = s.host("host.log", map[string]string{"level": level, "message": "reset-saver: " + message}, nil)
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
