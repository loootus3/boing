package subsusage

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func pctPtr(v float64) *float64 { return &v }

// failedPollTracker is a tracker whose last good measurement (short 92%, weekly 20%) is 6 minutes
// old and whose latest poll failed with a 429, while real requests keep succeeding.
func failedPollTracker(now time.Time) (*Tracker, []*coreauth.Auth) {
	tr := stateTracker(now)
	measured := now.Add(-6 * time.Minute)
	sr, wr := now.Add(2*time.Hour), now.Add(72*time.Hour)
	wins := []Window{{Kind: "short", UsedPercent: 92, ResetAt: &sr}, {Kind: "weekly", UsedPercent: 20, ResetAt: &wr}}
	tr.history.recordAnchor(&Entry{AuthID: "a.json", Windows: wins, DataAt: measured}, measured)
	tr.entries["a.json"] = &Entry{AuthID: "a.json", Error: "HTTP 429", Windows: wins, DataAt: measured}
	tr.history.mu.Lock()
	tr.history.recordOutcomeLocked("a.json", now.Add(-time.Minute), false)
	tr.history.mu.Unlock()
	return tr, []*coreauth.Auth{oauthClaude("a.json", "a@example.com")}
}

func TestOperableKeepsMeasuredPartOutOfTheCap(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tr, auths := failedPollTracker(now)
	tr.updateStatesLocked(auths, now)
	rt := tr.acct["a.json"]
	if rt.State != StateOperable || rt.Paused {
		t.Fatalf("92%% measured + one 429 poll, no cost: %+v, want operable and not paused", rt)
	}
	// Uncalibrated k = 2: 92 + 2*delta >= 100 needs delta >= 4 points, i.e. ~13.4 USD at 0.30 %/USD.
	addCost(tr.history, "a.json", now.Add(-2*time.Minute), 200_000_000)
	tr.updateStatesLocked(auths, now)
	if rt = tr.acct["a.json"]; !rt.Paused {
		t.Fatalf("with cost: %+v, want paused", rt)
	}
}

func TestFreshWindowsOfFailedPollCountAsMeasured(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tr, auths := failedPollTracker(now)
	tr.entries["a.json"].DataAt = now.Add(-2 * time.Minute)
	tr.updateStatesLocked(auths, now)
	if got := tr.acct["a.json"].State; got != StateOK {
		t.Fatalf("state = %s, want ok (windows under 5 min old)", got)
	}
}

func TestLookupFallsBackOnAnchorWhenEntryStaleOrMissing(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	reset := now.Add(3 * time.Hour)
	wins := []Window{{Kind: "weekly", UsedPercent: 100, ResetAt: &reset}}
	tr := stateTracker(now)
	tr.history.recordAnchor(&Entry{AuthID: "a", Windows: wins}, now.Add(-40*time.Minute))
	tr.entries["a"] = &Entry{AuthID: "a", Windows: wins, DataAt: now.Add(-40 * time.Minute)}
	info, ok := tr.lookup("a")
	if !ok || !info.Exhausted || !info.ResetAt.Equal(reset) || info.Paused || !info.FreeAt.Equal(reset) {
		t.Fatalf("stale entry: %+v %v", info, ok)
	}
	// After a restart there are no entries, only the persisted anchor.
	delete(tr.entries, "a")
	info, ok = tr.lookup("a")
	if !ok || !info.Exhausted || !info.ResetAt.Equal(reset) {
		t.Fatalf("restart: %+v %v", info, ok)
	}
	if _, ok := tr.lookup("unknown"); ok {
		t.Fatal("account without any data must stay unknown")
	}
}

func TestFableExhaustionSurvivesOperableAndFallback(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tr, auths := failedPollTracker(now)
	fr := now.Add(24 * time.Hour)
	wr := now.Add(72 * time.Hour)
	wins := []Window{{Kind: "weekly", UsedPercent: 20, ResetAt: &wr, FableLimitPercent: pctPtr(100), FableResetAt: &fr}}
	tr.history.recordAnchor(&Entry{AuthID: "a.json", Windows: wins}, now.Add(-6*time.Minute))
	tr.updateStatesLocked(auths, now)
	if tr.acct["a.json"].State != StateOperable {
		t.Fatalf("state = %s, want operable", tr.acct["a.json"].State)
	}
	if info, ok := tr.lookup("a.json"); !ok || !info.FableExhausted {
		t.Fatalf("operable: %+v %v, want fable exhausted", info, ok)
	}
	// Fallback: no entry, only the anchor.
	delete(tr.entries, "a.json")
	delete(tr.acct, "a.json")
	if info, ok := tr.lookup("a.json"); !ok || !info.FableExhausted {
		t.Fatalf("fallback: %+v %v, want fable exhausted", info, ok)
	}
	// Once Fable reset, it is no longer exhausted.
	tr.nowFn = func() time.Time { return now.Add(25 * time.Hour) }
	if info, _ := tr.lookup("a.json"); info.FableExhausted {
		t.Fatalf("after fable reset: %+v", info)
	}
}

func TestClaude429SharedBackoff(t *testing.T) {
	clock := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	calls := 0
	fail := true
	tr := &Tracker{
		entries:    make(map[string]*Entry),
		nowFn:      func() time.Time { return clock },
		pauseFn:    func(context.Context, time.Duration) error { return nil },
		lastUsedFn: func(string) time.Time { return time.Time{} },
	}
	tr.fetchFn = func(_ context.Context, a *coreauth.Auth) (*Entry, error) {
		calls++
		if fail {
			return &Entry{AuthID: a.ID, Provider: "claude", Error: "HTTP 429"}, &httpStatusError{Code: 429}
		}
		return &Entry{AuthID: a.ID, Provider: "claude", Windows: []Window{{Kind: "weekly", UsedPercent: 60}}, DataAt: clock}, nil
	}
	auths := []*coreauth.Auth{claudeAuth("a"), claudeAuth("b"), claudeAuth("c"), claudeAuth("d")}
	for i := 0; i < 60; i++ {
		tr.refreshAuths(context.Background(), true, auths)
		clock = clock.Add(30 * time.Second)
	}
	if calls > 6 {
		t.Fatalf("%d usage calls in 30 minutes of 429, want at most 6", calls)
	}
	if tr.claudeBackoff.step == 0 {
		t.Fatal("shared backoff not set")
	}
	// A success after the backoff clears the shared state and the others resume.
	fail = false
	clock = clock.Add(20 * time.Minute)
	tr.refreshAuths(context.Background(), true, auths)
	if tr.claudeBackoff.step != 0 || !tr.claudeBackoff.until.IsZero() {
		t.Fatalf("shared backoff not cleared: %+v", tr.claudeBackoff)
	}
	before := calls
	clock = clock.Add(time.Minute)
	tr.refreshAuths(context.Background(), true, auths)
	if calls-before < 3 {
		t.Fatalf("others did not resume: %d calls", calls-before)
	}
}

func TestClaude429DoesNotAbortCodex(t *testing.T) {
	clock := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var calls []string
	tr := &Tracker{
		entries:    make(map[string]*Entry),
		nowFn:      func() time.Time { return clock },
		pauseFn:    func(context.Context, time.Duration) error { return nil },
		lastUsedFn: func(string) time.Time { return time.Time{} },
	}
	tr.fetchFn = func(_ context.Context, a *coreauth.Auth) (*Entry, error) {
		calls = append(calls, a.ID)
		if a.Provider == "claude" {
			return &Entry{AuthID: a.ID, Provider: "claude"}, &httpStatusError{Code: 429}
		}
		return &Entry{AuthID: a.ID, Provider: "codex", Windows: []Window{{Kind: "weekly", UsedPercent: 10}}, DataAt: clock}, nil
	}
	auths := []*coreauth.Auth{claudeAuth("a"), claudeAuth("b"), {ID: "x", Provider: "codex"}}
	tr.refreshAuths(context.Background(), true, auths)
	if len(calls) != 2 || calls[0] != "a" || calls[1] != "x" {
		t.Fatalf("calls = %v, want [a x]", calls)
	}
}

func TestRefetchAfterResetZeroesWindowsWhenRefetchFails(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tr := stateTracker(now)
	sr, wr := now.Add(time.Hour), now.Add(48*time.Hour)
	tr.entries["a"] = &Entry{AuthID: "a", DataAt: now, Windows: []Window{
		{Kind: "short", UsedPercent: 100, ResetAt: &sr},
		{Kind: "weekly", UsedPercent: 100, ResetAt: &wr},
	}}
	tr.backoff = map[string]backoffState{"a": {step: firstBackoff, until: now.Add(time.Hour)}}
	tr.fetchFn = func(context.Context, *coreauth.Auth) (*Entry, error) {
		return &Entry{AuthID: "a"}, &httpStatusError{Code: 429}
	}
	if info, _ := tr.lookup("a"); !info.Exhausted {
		t.Fatal("precondition: exhausted before the reset")
	}
	tr.refetchOne(context.Background(), oauthClaude("a", "a@example.com"), "full", true)
	if info, ok := tr.lookup("a"); !ok || info.Exhausted {
		t.Fatalf("after reset with failed refetch: %+v %v, want not exhausted", info, ok)
	}
	if _, ok := tr.backoff["a"]; ok {
		t.Fatal("backoff not cleared")
	}
	// A session reset leaves the weekly window alone.
	tr.entries["a"] = &Entry{AuthID: "a", DataAt: now, Windows: []Window{{Kind: "weekly", UsedPercent: 100, ResetAt: &wr}}}
	tr.refetchOne(context.Background(), oauthClaude("a", "a@example.com"), "session", true)
	if info, _ := tr.lookup("a"); !info.Exhausted {
		t.Fatal("session reset must not clear the weekly window")
	}
}

func TestSpendByUsesExpiringCredit(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	wr := now.Add(72 * time.Hour)
	mk := func(exp time.Duration) *Entry {
		ex := now.Add(exp)
		return &Entry{Windows: []Window{{Kind: "weekly", UsedPercent: 10, ResetAt: &wr}},
			ResetCredits: &ResetCredits{Available: 1, Options: []ResetOption{{Kind: "weekly", Available: 1, ExpiresAt: &ex}}}}
	}
	if got := mk(6 * time.Hour).resetInfoAt(now).SpendBy; !got.Equal(now.Add(6*time.Hour - spendByLead)) {
		t.Fatalf("SpendBy = %v", got)
	}
	if got := mk(5 * 24 * time.Hour).resetInfoAt(now).SpendBy; !got.Equal(wr) {
		t.Fatalf("late credit: SpendBy = %v, want the weekly reset", got)
	}
	if got := mk(10 * time.Minute).resetInfoAt(now).SpendBy; !got.Equal(wr) {
		t.Fatalf("credit expiring before the lead: SpendBy = %v, want the weekly reset", got)
	}
}

func TestAnchorJSONBackwardCompatible(t *testing.T) {
	var a anchorRec
	if err := json.Unmarshal([]byte(`{"t":1,"w":5,"wr":10}`), &a); err != nil || a.Fable != nil || a.FableReset != 0 {
		t.Fatalf("old anchor: %+v %v", a, err)
	}
}
