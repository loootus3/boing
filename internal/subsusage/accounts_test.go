package subsusage

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const fakeAccess = "sk-ant-oat01-SECRETACCESSTOKENxxxxxxxxxxxxxxxxxxxxxxxx"
const fakeRefresh = "sk-ant-ort01-SECRETREFRESHTOKENyyyyyyyyyyyyyyyyyyyyyyy"

func oauthClaude(id, email string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:         id,
		Provider:   "claude",
		Attributes: map[string]string{"auth_kind": "oauth"},
		Metadata:   map[string]any{"email": email, "access_token": fakeAccess, "refresh_token": fakeRefresh, "type": "claude"},
	}
}

// stateTracker is a tracker with its own history, a fixed clock and the given entries.
func stateTracker(now time.Time) *Tracker {
	return &Tracker{
		entries: make(map[string]*Entry),
		history: &History{data: newHistoryData()},
		nowFn:   func() time.Time { return now },
	}
}

// addCost records n requests of one model on an account at `at` (opus 5.5 list price).
func addCost(h *History, id string, at time.Time, inputTokens int64) {
	hour := at.Truncate(time.Hour).Unix()
	if h.data.Hours[id] == nil {
		h.data.Hours[id] = map[int64]*hourStat{}
	}
	st := h.data.Hours[id][hour]
	if st == nil {
		st = &hourStat{Models: map[string]*modelStat{}}
		h.data.Hours[id][hour] = st
	}
	ms := st.Models["claude-opus-5-5"]
	if ms == nil {
		ms = &modelStat{}
		st.Models["claude-opus-5-5"] = ms
	}
	ms.Requests++
	ms.Input += inputTokens
}

func TestClassifyState(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-3 * time.Minute)
	old := now.Add(-time.Hour)
	cases := []struct {
		name string
		in   stateInput
		want AccountState
	}{
		{"measured", stateInput{MeasureOK: true, LastSuccess: recent, Now: now}, StateOK},
		{"measure fails, recent real success -> operable", stateInput{LastSuccess: recent, Now: now}, StateOperable},
		{"measure fails, no recent success -> ok (nothing to go on)", stateInput{LastSuccess: old, Now: now}, StateOK},
		{"operable is sticky while the measurement fails", stateInput{WasOperable: true, LastSuccess: old, Now: now}, StateOperable},
		{"operable -> ok on a good measurement", stateInput{WasOperable: true, MeasureOK: true, Now: now}, StateOK},
		{"real 429 -> limited, even when operable", stateInput{WasOperable: true, LimitedUntil: now.Add(time.Hour), LastSuccess: recent, Now: now}, StateLimited},
		{"expired cooldown is not limited", stateInput{LimitedUntil: now.Add(-time.Minute), MeasureOK: true, Now: now}, StateOK},
		{"broken refresh -> reconnect, never operable", stateInput{LoginBroken: true, WasOperable: true, LastSuccess: recent, Now: now}, StateReconnect},
		{"broken refresh beats cooldown", stateInput{LoginBroken: true, LimitedUntil: now.Add(time.Hour), Now: now}, StateReconnect},
		{"disabled", stateInput{Disabled: true, LoginBroken: true, Now: now}, StateDisabled},
	}
	for _, c := range cases {
		if got := classifyState(c.in); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestStateTransitionsThroughTracker(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	tr := stateTracker(now)
	h := tr.history
	a := oauthClaude("a.json", "a@example.com")
	auths := []*coreauth.Auth{a}

	// OK: fresh measurement.
	tr.entries["a.json"] = &Entry{AuthID: "a.json", Windows: []Window{{Kind: "short", UsedPercent: 10}, {Kind: "weekly", UsedPercent: 20}}, DataAt: now}
	h.recordAnchor(tr.entries["a.json"], now)
	tr.updateStatesLocked(auths, now)
	if got := tr.acct["a.json"].State; got != StateOK {
		t.Fatalf("measured: %s, want ok", got)
	}

	// The measurement starts failing (429) while real requests succeed: operable.
	now = now.Add(5 * time.Minute)
	tr.entries["a.json"] = &Entry{AuthID: "a.json", Error: "HTTP 429", Windows: tr.entries["a.json"].Windows, DataAt: now.Add(-5 * time.Minute)}
	h.mu.Lock()
	h.recordOutcomeLocked("a.json", now.Add(-time.Minute), false)
	h.mu.Unlock()
	tr.updateStatesLocked(auths, now)
	rt := tr.acct["a.json"]
	if rt.State != StateOperable || rt.Est == nil || rt.Paused {
		t.Fatalf("after failed measurement: %+v, want operable, estimated, not paused", rt)
	}
	if info, ok := tr.lookup("a.json"); !ok || info.Paused {
		t.Fatalf("lookup of operable account: %+v %v, want unpaused info", info, ok)
	}

	// Heavy use pushes the estimate past the cap: out of the rotation.
	addCost(h, "a.json", now.Add(-2*time.Minute), 200_000_000) // far more than a 5h window
	tr.updateStatesLocked(auths, now)
	rt = tr.acct["a.json"]
	if rt.State != StateOperable || !rt.Paused {
		t.Fatalf("over the cap: %+v, want paused operable", rt)
	}
	if info, ok := tr.lookup("a.json"); !ok || !info.Paused {
		t.Fatalf("lookup over the cap: %+v %v, want paused", info, ok)
	}

	// A good measurement brings it back to ok with real numbers.
	now = now.Add(time.Minute)
	tr.entries["a.json"] = &Entry{AuthID: "a.json", Windows: []Window{{Kind: "short", UsedPercent: 40}, {Kind: "weekly", UsedPercent: 30}}, DataAt: now}
	tr.updateStatesLocked(auths, now)
	if got := tr.acct["a.json"].State; got != StateOK {
		t.Fatalf("after good measurement: %s, want ok", got)
	}

	// A real 429 puts it in cooldown.
	a.ModelStates = map[string]*coreauth.ModelState{"claude-opus-5-5": {Unavailable: true, NextRetryAfter: now.Add(30 * time.Minute), LastError: &coreauth.Error{HTTPStatus: 429, Message: "rate_limit_error"}}}
	tr.updateStatesLocked(auths, now)
	rt = tr.acct["a.json"]
	if rt.State != StateLimited || !rt.LimitedUntil.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("after real 429: %+v, want limited for 30m", rt)
	}

	// A broken refresh is reconnect, never operable, even with recent successes.
	a.ModelStates = nil
	a.RequiresSignIn = true
	a.RefreshError = &coreauth.Error{Message: `token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Refresh token expired"}`}
	tr.entries["a.json"].Error = "HTTP 429"
	tr.updateStatesLocked(auths, now)
	rt = tr.acct["a.json"]
	if rt.State == StateReconnect || rt.LoginProblem != "" {
		t.Fatalf("fresh refresh failure: %+v, want no reconnect yet (grace)", rt)
	}
	// Still failing 31 minutes later with no successful request since: reconnect.
	now = now.Add(31 * time.Minute)
	tr.updateStatesLocked(auths, now)
	rt = tr.acct["a.json"]
	if rt.State != StateReconnect || !strings.Contains(rt.LoginProblem, "expirado") {
		t.Fatalf("broken refresh after grace: %+v, want reconnect with expired-token problem", rt)
	}
	// A successful request clears the reconnect request at once (the login works after all).
	h.mu.Lock()
	h.recordOutcomeLocked("a.json", now, false)
	h.mu.Unlock()
	tr.updateStatesLocked(auths, now)
	if rt = tr.acct["a.json"]; rt.State == StateReconnect {
		t.Fatalf("after a successful request: %+v, want no reconnect", rt)
	}
}

func TestLoginBrokenNeedsGraceWithoutSuccess(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		seen     bool
		badSince time.Time
		lastOK   time.Time
		want     bool
	}{
		{"no problem", false, now.Add(-time.Hour), time.Time{}, false},
		{"just started failing", true, now.Add(-5 * time.Minute), time.Time{}, false},
		{"failing 31m, never succeeded since start", true, now.Add(-31 * time.Minute), time.Time{}, true},
		{"failing 31m but a request succeeded 10m ago", true, now.Add(-31 * time.Minute), now.Add(-10 * time.Minute), false},
		{"failing 2h, last success 40m ago", true, now.Add(-2 * time.Hour), now.Add(-40 * time.Minute), true},
	}
	for _, c := range cases {
		if got := loginBrokenFor(c.seen, c.badSince, c.lastOK, now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLimitedStateIgnoresFableOnly(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	a := oauthClaude("a", "a@example.com")
	a.ModelStates = map[string]*coreauth.ModelState{"claude-fable-5-2": {Unavailable: true, NextRetryAfter: now.Add(time.Hour), LastError: &coreauth.Error{HTTPStatus: 429}}}
	if until, models := limitedState(a, now); !until.IsZero() || len(models) != 1 {
		t.Fatalf("fable-only cooldown: until=%v models=%v, want no account limit but the model listed", until, models)
	}
	a.ModelStates["claude-opus-5-5"] = &coreauth.ModelState{Unavailable: true, NextRetryAfter: now.Add(time.Hour), LastError: &coreauth.Error{HTTPStatus: 502}}
	if until, _ := limitedState(a, now); !until.IsZero() {
		t.Fatalf("5xx cooldown counted as a rate limit: until=%v", until)
	}
	a.Quota = coreauth.QuotaState{Exceeded: true, NextRecoverAt: now.Add(2 * time.Hour)}
	if until, _ := limitedState(a, now); !until.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("account quota cooldown: until=%v, want +2h", until)
	}
}

func TestEstimateWithoutCalibrationUsesConservativeFactor(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	h := &History{data: newHistoryData()}
	at := now.Add(-30 * time.Minute)
	short, weekly := 20.0, 50.0
	anc := anchorRec{T: at.Unix(), Short: &short, Weekly: &weekly, ShortReset: now.Add(2 * time.Hour).Unix(), WeeklyReset: now.Add(48 * time.Hour).Unix()}
	cal := h.calibrate("a", now)
	if cal.ShortOK || cal.WeeklyOK {
		t.Fatalf("empty history calibrated: %+v", cal)
	}
	cost := func(time.Time) float64 { return 10 } // $10 since the measurement
	est := estimateUsage(anc, true, cal, now, cost)
	if want := 20 + 10*defaultShortFactor; !near(est.Short.Used, want) {
		t.Errorf("5h estimate %.2f, want %.2f", est.Short.Used, want)
	}
	if want := 50 + 10*defaultWeeklyFactor; !near(est.Weekly.Used, want) {
		t.Errorf("weekly estimate %.2f, want %.2f", est.Weekly.Used, want)
	}
	if est.Calibrated {
		t.Error("estimate marked calibrated without calibration")
	}
}

func TestEstimateWithCalibration(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	h := &History{data: newHistoryData()}
	// Twelve 3h steps; each spends 6 hours' worth of requests and uses 2% of the 5h window and 1% of
	// the weekly one: 2%/$X and 1%/$X.
	start := now.Add(-40 * time.Hour)
	remS, remW := 90.0, 80.0
	for i := 0; i <= 12; i++ {
		at := start.Add(time.Duration(i) * 3 * time.Hour)
		s, w := remS, remW
		h.data.Quota["a"] = append(h.data.Quota["a"], quotaPoint{T: at.Unix(), Short: &s, Weekly: &w})
		if i < 12 {
			for k := 0; k < 3; k++ {
				addCost(h, "a", at.Add(time.Duration(k)*time.Hour+30*time.Minute), 1_000_000)
			}
		}
		remS -= 2
		remW -= 1
	}
	h.mu.Lock()
	stepCost := costBetweenLocked(h.data.Hours["a"], start, start.Add(3*time.Hour), now)
	h.mu.Unlock()
	if stepCost < calibMinCost {
		t.Fatalf("test setup: step cost %.2f below calibMinCost", stepCost)
	}
	cal := h.calibrate("a", now)
	if !cal.ShortOK {
		t.Fatalf("5h not calibrated: %+v", cal)
	}
	if want := 2 / stepCost; !near(cal.Short, want) {
		t.Errorf("5h factor %.4f, want %.4f", cal.Short, want)
	}
	// Weekly pairs need 8h+ spans: the 3h samples still pair up (i -> i+3).
	if !cal.WeeklyOK {
		t.Fatalf("weekly not calibrated: %+v", cal)
	}
	sf, _ := cal.factors()
	if sf == defaultShortFactor {
		t.Error("calibrated factor fell back to the default")
	}
}

func TestEstimateWindowRollsOverReset(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	at := now.Add(-6 * time.Hour)
	reset := now.Add(-time.Hour) // the 5h window reset an hour ago
	var from time.Time
	cost := func(f time.Time) float64 { from = f; return 5 }
	w := estimateWindow(95, true, at, reset, shortWindow, now, cost, 1)
	if !from.Equal(reset) || !near(w.Used, 5) || !w.ResetAt.Equal(reset.Add(shortWindow)) {
		t.Fatalf("rolled window: used=%.1f reset=%v from=%v", w.Used, w.ResetAt, from)
	}
}

func TestCleanErrorTextDropsSecrets(t *testing.T) {
	in := "upstream 401: Bearer " + fakeAccess + " refresh=" + fakeRefresh + " for account x@y.com"
	out := cleanErrorText(in)
	if strings.Contains(out, "SECRET") || strings.Contains(out, "sk-ant") {
		t.Fatalf("secret survived: %q", out)
	}
	if !strings.Contains(out, "x@y.com") {
		t.Fatalf("e-mail removed: %q", out)
	}
}

// renderServer registers the pages with a tracker over a real auth manager holding fake accounts
// in every state.
func renderServer(t *testing.T) (*gin.Engine, func()) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	now := time.Now()
	m := coreauth.NewManager(nil, nil, nil)
	ok := oauthClaude("ok.json", "ok@example.com")
	limited := oauthClaude("limited.json", "limited@example.com")
	limited.Quota = coreauth.QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(time.Hour)}
	operable := oauthClaude("operable.json", "operable@example.com")
	reconnect := oauthClaude("reconnect.json", "reconnect@example.com")
	reconnect.LastError = &coreauth.Error{Message: "refresh failed: Bearer " + fakeAccess}
	disabled := oauthClaude("disabled.json", "disabled@example.com")
	disabled.Disabled = true
	apiKey := &coreauth.Auth{ID: "key", Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-api03-SECRETAPIKEYzzzzzzzzzzzzzzzzzzzzzzzzzzzz"}}
	for _, a := range []*coreauth.Auth{ok, limited, operable, reconnect, disabled, apiKey} {
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatalf("register %s: %v", a.ID, err)
		}
	}
	// RequiresSignIn is runtime-only: set it on the registered copy.
	for _, a := range m.List() {
		if a.ID == "reconnect.json" {
			a.RequiresSignIn = true
			a.RefreshError = &coreauth.Error{Message: "invalid_grant: Refresh token expired"}
		}
	}

	tr := stateTracker(now)
	tr.manager = m
	h := tr.history
	win := func(s, w float64) []Window {
		r := now.Add(3 * time.Hour)
		return []Window{{Kind: "short", Label: "5 horas", UsedPercent: s, ResetAt: &r}, {Kind: "weekly", Label: "Semanal", UsedPercent: w}}
	}
	tr.entries["ok.json"] = &Entry{AuthID: "ok.json", Provider: "claude", Windows: win(10, 20), DataAt: now}
	tr.entries["limited.json"] = &Entry{AuthID: "limited.json", Provider: "claude", Windows: win(50, 60), DataAt: now}
	opEntry := &Entry{AuthID: "operable.json", Provider: "claude", Windows: win(30, 40), DataAt: now.Add(-20 * time.Minute)}
	h.recordAnchor(opEntry, now.Add(-20*time.Minute))
	opEntry.Error = "HTTP 429"
	tr.entries["operable.json"] = opEntry
	h.mu.Lock()
	h.recordOutcomeLocked("operable.json", now.Add(-time.Minute), false)
	h.mu.Unlock()
	tr.entries["reconnect.json"] = &Entry{AuthID: "reconnect.json", Provider: "claude", Error: "HTTP 401"}
	tr.acct = map[string]*acctRuntime{"reconnect.json": {State: StateOK, LoginBadSince: now.Add(-time.Hour)}}
	tr.updateStatesLocked(m.List(), now)

	prev := defaultTracker
	defaultTracker = tr
	engine := gin.New()
	Register(engine, Handlers{})
	return engine, func() { defaultTracker = prev }
}

func get(t *testing.T, engine *gin.Engine, path string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "127.0.0.1:5555"
	req.Host = "localhost:8317"
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d", path, rec.Code)
	}
	body, _ := io.ReadAll(rec.Body)
	return string(body)
}

func TestAccountPagesRenderEveryStateWithoutSecrets(t *testing.T) {
	engine, restore := renderServer(t)
	defer restore()

	page := get(t, engine, "/accounts")
	if !strings.Contains(page, "Renovar") || !strings.Contains(page, "/usage/api/accounts") {
		t.Fatal("/accounts page missing its controls")
	}
	api := get(t, engine, "/usage/api/accounts")
	for _, want := range []string{`"state":"ok"`, `"state":"limited"`, `"state":"operable"`, `"state":"reconnect"`, `"state":"disabled"`, `"estimated":true`, "operable@example.com"} {
		if !strings.Contains(api, want) {
			t.Errorf("/usage/api/accounts missing %s", want)
		}
	}
	data := get(t, engine, "/usage/api/data")
	for _, want := range []string{`"state":"operable"`, `"state":"reconnect"`, `"estimated":true`} {
		if !strings.Contains(data, want) {
			t.Errorf("/usage/api/data missing %s", want)
		}
	}
	usage := get(t, engine, "/usage")
	if !strings.Contains(usage, "acctAlerts") || !strings.Contains(usage, "medição indisponível desde") {
		t.Error("/usage page missing the account alerts")
	}
	for name, body := range map[string]string{"accounts page": page, "accounts api": api, "data api": data, "usage page": usage} {
		for _, secret := range []string{"SECRET", "sk-ant-"} {
			if strings.Contains(body, secret) {
				t.Errorf("%s leaks %q", name, secret)
			}
		}
	}
	if strings.Contains(api, `"auth_id":"key"`) || strings.Contains(data, `"auth_id":"key"`) {
		t.Error("API-key credential listed as an account")
	}
}
