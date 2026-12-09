package subsusage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// Account states shown on /accounts and /usage.
//
//   - ok: usage is measured (or nothing suggests a problem).
//   - limited: the proxy paused the account after a real 429 from Anthropic (cooldown).
//   - operable: the usage measurement fails (429 or error) but real requests on the account kept
//     succeeding, so it stays in the normal rotation on an ESTIMATED usage until the estimate
//     is high enough to pause it (see usageEstimate.overCap). It ends on a good measurement (back to ok), on a real
//     429 (limited) or when the login breaks (reconnect).
//   - reconnect: the login or its token refresh fails; without a valid token nothing works, so a
//     broken login never counts as operable.
//   - disabled: switched off in the auth file.
type AccountState string

const (
	StateOK        AccountState = "ok"
	StateLimited   AccountState = "limited"
	StateOperable  AccountState = "operable"
	StateReconnect AccountState = "reconnect"
	StateDisabled  AccountState = "disabled"
)

const (
	// operableRecent is how recent a successful real request must be for an account whose usage
	// measurement fails to become operable.
	operableRecent = 10 * time.Minute
	// measureGrace is how young the windows of a failed poll must be to still count as measured.
	measureGrace = 5 * time.Minute
	// loginGrace is how long a login problem must last, with no successful request in the
	// meantime, before the account asks to be reconnected. A single failed refresh or 401 that
	// the next request survives does not count.
	loginGrace = 30 * time.Minute
	// calibTTL is how long an account's calibration is reused.
	calibTTL = 30 * time.Minute
	// testGap is the minimum time between two test calls of the same account.
	testGap = 30 * time.Second
	// testModel and testModelFallback are used for the minimal test call after a renewal.
	testModel         = "claude-haiku-5-5"
	testModelFallback = "claude-haiku-4-5-20251001"
)

// stateInput is everything classifyState needs about one account.
type stateInput struct {
	Disabled     bool
	LoginBroken  bool
	LimitedUntil time.Time // zero when not in cooldown
	MeasureOK    bool      // a fresh, successful usage measurement exists
	WasOperable  bool
	LastSuccess  time.Time // last successful real request
	Now          time.Time
}

// classifyState is the account state machine (see AccountState).
func classifyState(in stateInput) AccountState {
	switch {
	case in.Disabled:
		return StateDisabled
	case in.LoginBroken:
		return StateReconnect
	case in.LimitedUntil.After(in.Now):
		return StateLimited
	case in.MeasureOK:
		return StateOK
	case in.WasOperable:
		return StateOperable
	case !in.LastSuccess.IsZero() && in.Now.Sub(in.LastSuccess) <= operableRecent:
		return StateOperable
	}
	return StateOK
}

// acctRuntime is the computed state of one account, refreshed every poll round.
type acctRuntime struct {
	State         AccountState
	Since         time.Time // when the account entered State
	OperableSince time.Time // when it became operable; zero when not operable
	LimitedUntil  time.Time
	LimitedModels []string
	Est           *usageEstimate
	Paused        bool // operable and estimated over the pause cap: out of the rotation
	LoginProblem  string
	LoginHint     string
	// LoginBadSince is when the current login problem was first seen (zero without one). The
	// account only turns "reconnect" after loginGrace without a successful request.
	LoginBadSince time.Time
}

type calibCache struct {
	cal calibration
	at  time.Time
}

// loginProblem reports whether a credential's login or token refresh is broken, with a short
// description free of secrets.
func loginProblem(a *coreauth.Auth, e *Entry) (bool, string) {
	if a == nil {
		return false, ""
	}
	if e != nil && strings.Contains(e.Error, "HTTP 401") {
		return true, "a Anthropic recusou o token (HTTP 401)"
	}
	refreshMsg := ""
	if a.RefreshError != nil {
		refreshMsg = strings.ToLower(a.RefreshError.Message + " " + a.RefreshError.Code)
	}
	status := strings.ToLower(a.StatusMessage)
	switch {
	case a.RequiresSignIn:
		return true, "a renovação do login falhou e exige entrar de novo" + refreshDetail(refreshMsg)
	case strings.Contains(status, "invalid_grant") || strings.Contains(refreshMsg, "invalid_grant"):
		return true, "o refresh token foi recusado (invalid_grant)" + refreshDetail(refreshMsg)
	case strings.Contains(refreshMsg, "sign-in") || strings.Contains(refreshMsg, "refresh token invalid"):
		return true, "a renovação do login falhou" + refreshDetail(refreshMsg)
	}
	return false, ""
}

func refreshDetail(msg string) string {
	switch {
	case strings.Contains(msg, "expired"):
		return ": refresh token expirado"
	case strings.Contains(msg, "revoked"):
		return ": refresh token revogado"
	case strings.Contains(msg, "not found"), strings.Contains(msg, "invalid"):
		return ": refresh token inválido"
	}
	return ""
}

// loginBrokenFor reports whether a login problem seen since badSince counts as broken: it must
// have lasted loginGrace and no request may have succeeded in the last loginGrace.
func loginBrokenFor(problemSeen bool, badSince, lastOK, now time.Time) bool {
	if !problemSeen || badSince.IsZero() || now.Sub(badSince) < loginGrace {
		return false
	}
	return lastOK.IsZero() || now.Sub(lastOK) >= loginGrace
}

// isFableKey reports whether a model key names a Fable model (own allowance, not a whole-account limit).
func isFableKey(model string) bool { return strings.Contains(strings.ToLower(model), "fable") }

// limitedState returns until when the proxy keeps a credential in cooldown after real rate limits
// (zero when it does not) and the models in cooldown. A cooldown of Fable models alone does not
// limit the account: Fable has its own allowance.
func limitedState(a *coreauth.Auth, now time.Time) (time.Time, []string) {
	if a == nil {
		return time.Time{}, nil
	}
	var until time.Time
	later := func(t time.Time) {
		if t.After(now) && t.After(until) {
			until = t
		}
	}
	// Only rate limits count: the conductor also cools credentials down after 5xx, 401 or 403.
	if a.Quota.Exceeded {
		later(a.Quota.NextRecoverAt)
	}
	if a.Unavailable && isRateLimitErr(a.LastError) {
		later(a.NextRetryAfter)
	}
	var models []string
	var modelUntil time.Time
	for name, st := range a.ModelStates {
		if st == nil {
			continue
		}
		t := time.Time{}
		if st.Unavailable && st.NextRetryAfter.After(now) && (st.Quota.Exceeded || isRateLimitErr(st.LastError)) {
			t = st.NextRetryAfter
		}
		if st.Quota.Exceeded && st.Quota.NextRecoverAt.After(t) {
			t = st.Quota.NextRecoverAt
		}
		if !t.After(now) {
			continue
		}
		models = append(models, name)
		if !isFableKey(name) && t.After(modelUntil) {
			modelUntil = t
		}
	}
	sort.Strings(models)
	if until.IsZero() {
		until = modelUntil
	}
	return until, models
}

// isRateLimitErr reports whether a recorded upstream error is a rate limit (HTTP 429).
func isRateLimitErr(e *coreauth.Error) bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == 429 {
		return true
	}
	m := strings.ToLower(e.Message + " " + e.Code)
	return strings.Contains(m, "rate_limit") || strings.Contains(m, "rate limit") || strings.Contains(m, "429")
}

// measureOK reports whether e holds a fresh, successful usage measurement. A failed poll that
// still carries windows measured under measureGrace ago counts too: one 429 must not turn a
// measured account into an estimated one.
func measureOK(e *Entry, now time.Time) bool {
	if e == nil || len(e.Windows) == 0 {
		return false
	}
	if e.Error == "" {
		return now.Sub(e.DataAt) <= staleAfter
	}
	return now.Sub(e.DataAt) < measureGrace
}

// calibrationFor returns an account's cached calibration, recomputing it after calibTTL.
// t.mu must be held for writing.
func (t *Tracker) calibrationForLocked(authID string, now time.Time) calibration {
	if c, ok := t.calib[authID]; ok && now.Sub(c.at) < calibTTL {
		return c.cal
	}
	cal := t.hist().calibrate(authID, now)
	if t.calib == nil {
		t.calib = make(map[string]calibCache)
	}
	t.calib[authID] = calibCache{cal: cal, at: now}
	return cal
}

func (t *Tracker) hist() *History {
	if t.history != nil {
		return t.history
	}
	return defaultHistory
}

// updateStatesLocked recomputes the state of every tracked Claude account. t.mu must be held for
// writing; it takes the history lock, never the other way round.
func (t *Tracker) updateStatesLocked(auths []*coreauth.Auth, now time.Time) {
	if t.acct == nil {
		t.acct = make(map[string]*acctRuntime)
	}
	seen := make(map[string]bool, len(auths))
	h := t.hist()
	for _, a := range auths {
		if !isClaudeOAuth(a) {
			continue
		}
		seen[a.ID] = true
		prev := t.acct[a.ID]
		e := t.entries[a.ID]
		problemSeen, problem := loginProblem(a, e)
		lastOK, _ := h.outcomes(a.ID)
		var badSince time.Time
		if problemSeen {
			badSince = now
			if prev != nil && !prev.LoginBadSince.IsZero() {
				badSince = prev.LoginBadSince
			}
		}
		broken := loginBrokenFor(problemSeen, badSince, lastOK, now)
		until, models := limitedState(a, now)
		in := stateInput{
			Disabled:     a.Disabled,
			LoginBroken:  broken,
			LimitedUntil: until,
			MeasureOK:    measureOK(e, now),
			WasOperable:  prev != nil && prev.State == StateOperable,
			LastSuccess:  lastOK,
			Now:          now,
		}
		rt := &acctRuntime{State: classifyState(in), LimitedUntil: until, LimitedModels: models, LoginBadSince: badSince}
		if broken {
			rt.LoginProblem = problem
		}
		if prev != nil && prev.State == rt.State {
			rt.Since = prev.Since
			rt.OperableSince = prev.OperableSince
		} else {
			rt.Since = now
			if prev != nil || rt.State != StateOK {
				log.Infof("subsusage: account %s is now %s", accountLabel(a), rt.State)
			}
		}
		if rt.State == StateOperable {
			if rt.OperableSince.IsZero() {
				rt.OperableSince = now
			}
			anc, hasAnc := h.anchor(a.ID)
			cal := t.calibrationForLocked(a.ID, now)
			est := estimateUsage(anc, hasAnc, cal, now, func(from time.Time) float64 { return h.costSince(a.ID, from, now) })
			rt.Est = &est
			rt.Paused = est.overCap()
		}
		if broken {
			rt.LoginHint = t.loginHintLocked(a, now)
		}
		t.acct[a.ID] = rt
	}
	for id := range t.acct {
		if !seen[id] {
			delete(t.acct, id)
		}
	}
}

func accountLabel(a *coreauth.Auth) string {
	if email := oauthEmail(a); email != "" {
		return email
	}
	return a.ID
}

// oauthEmail returns the account e-mail of an OAuth credential. AccountInfo returns the API key
// itself for API-key credentials, so it must never be used for display without this check.
func oauthEmail(a *coreauth.Auth) string {
	if a == nil || a.AuthKind() != coreauth.AuthKindOAuth {
		return ""
	}
	_, email := a.AccountInfo()
	return email
}

// isClaudeOAuth reports whether a credential is a Claude subscription login.
func isClaudeOAuth(a *coreauth.Auth) bool {
	return a != nil && strings.EqualFold(a.Provider, "claude") && a.AuthKind() == coreauth.AuthKindOAuth
}

// claudeCodeEmailTTL is how long the e-mail of the local Claude Code login is cached.
const claudeCodeEmailTTL = 10 * time.Minute

// localClaudeCodeEmail returns the account e-mail of the Claude Code login on this machine
// (~/.claude.json), read without touching its credentials. t.mu must be held for writing.
func (t *Tracker) localClaudeCodeEmailLocked(now time.Time) string {
	if now.Sub(t.ccEmailAt) < claudeCodeEmailTTL {
		return t.ccEmail
	}
	t.ccEmailAt = now
	t.ccEmail = ""
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil {
		return ""
	}
	var cfg struct {
		OAuthAccount struct {
			EmailAddress string `json:"emailAddress"`
		} `json:"oauthAccount"`
	}
	if json.Unmarshal(raw, &cfg) == nil {
		t.ccEmail = strings.ToLower(strings.TrimSpace(cfg.OAuthAccount.EmailAddress))
	}
	return t.ccEmail
}

// loginHintLocked explains the likely cause of a broken refresh. Anthropic rotates refresh
// tokens: when two programs hold the same login, the first to renew invalidates the other's.
func (t *Tracker) loginHintLocked(a *coreauth.Auth, now time.Time) string {
	email := strings.ToLower(strings.TrimSpace(oauthEmail(a)))
	if email != "" && email == t.localClaudeCodeEmailLocked(now) {
		return "Este mesmo login (" + email + ") também está no Claude Code desta máquina (~/.claude). " +
			"A Anthropic troca o refresh token a cada renovação: quando um dos dois renova, o do outro deixa de valer. " +
			"Use contas diferentes no proxy e no Claude Code, ou faça o Claude Code usar o proxy em vez do próprio login."
	}
	return "Se este login também é usado em outro programa (Claude Code, outro proxy, outra máquina), " +
		"a renovação de um invalida o refresh token do outro. Renove aqui e evite usar o mesmo login em dois lugares."
}

// stateOf returns a copy of an account's computed state, or nil.
func (t *Tracker) stateOfLocked(authID string) *acctRuntime {
	rt := t.acct[authID]
	if rt == nil {
		return nil
	}
	c := *rt
	return &c
}

// estimatedWindows turns an estimate into windows for the page, keeping labels and durations of
// the last known windows.
func estimatedWindows(est *usageEstimate, last []Window) []Window {
	short := Window{Kind: "short", Label: "5 horas", DurationSec: int64(shortWindow / time.Second)}
	weekly := Window{Kind: "weekly", Label: "Semanal", DurationSec: int64(weeklyWindow / time.Second)}
	for _, w := range last {
		switch w.Kind {
		case "short":
			short.Label = w.Label
		case "weekly":
			weekly.Label = w.Label
		}
	}
	set := func(w *Window, e windowEstimate) {
		w.UsedPercent = e.Used
		w.Estimated = true
		if !e.ResetAt.IsZero() {
			r := e.ResetAt
			w.ResetAt = &r
		}
	}
	set(&short, est.Short)
	set(&weekly, est.Weekly)
	return []Window{short, weekly}
}

// secretish matches substrings that could be tokens or keys, so they never reach a page.
var secretish = regexp.MustCompile(`(?i)(bearer\s+\S+|sk-ant-\S+|[A-Za-z0-9_\-\.]{28,})`)

// cleanErrorText shortens an upstream error for display and removes anything that looks secret.
func cleanErrorText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = secretish.ReplaceAllString(s, "…")
	if r := []rune(s); len(r) > 220 {
		s = string(r[:220]) + "…"
	}
	return s
}

// AccountView is one account on /accounts. It never carries tokens.
type AccountView struct {
	AuthID        string     `json:"auth_id"`
	Provider      string     `json:"provider"`
	Email         string     `json:"email"`
	Name          string     `json:"name,omitempty"`
	Plan          string     `json:"plan,omitempty"`
	Mode          string     `json:"mode"`
	State         string     `json:"state"`
	StateSince    *time.Time `json:"state_since,omitempty"`
	StateUntil    *time.Time `json:"state_until,omitempty"`
	LimitedModels []string   `json:"limited_models,omitempty"`
	Paused        bool       `json:"paused,omitempty"`
	Estimated     bool       `json:"estimated,omitempty"`
	Calibrated    bool       `json:"calibrated,omitempty"`
	MeasuredAt    *time.Time `json:"measured_at,omitempty"`
	MeasureError  string     `json:"measure_error,omitempty"`
	MeasureRetry  *time.Time `json:"measure_retry_at,omitempty"`
	Windows       []Window   `json:"windows"`
	LastSuccess   *time.Time `json:"last_success,omitempty"`
	LastFailure   *time.Time `json:"last_failure,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	LoginProblem  string     `json:"login_problem,omitempty"`
	LoginHint     string     `json:"login_hint,omitempty"`
	TokenExpires  *time.Time `json:"token_expires,omitempty"`
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// tokenExpiry reads the access-token expiry of a credential (metadata "expired"), not the token.
func tokenExpiry(a *coreauth.Auth) time.Time {
	if a == nil || a.Metadata == nil {
		return time.Time{}
	}
	s, _ := a.Metadata["expired"].(string)
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Accounts returns the Claude accounts for /accounts, in display order.
func (t *Tracker) Accounts() []AccountView {
	t.mu.RLock()
	manager := t.manager
	t.mu.RUnlock()
	if manager == nil {
		return nil
	}
	var auths []*coreauth.Auth
	for _, a := range manager.List() {
		if isClaudeOAuth(a) {
			auths = append(auths, a)
		}
	}
	sort.SliceStable(auths, func(i, j int) bool { return accountLabel(auths[i]) < accountLabel(auths[j]) })
	h := t.hist()
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]AccountView, 0, len(auths))
	for _, a := range auths {
		email := oauthEmail(a)
		if email == "" {
			email = a.Label
		}
		v := AccountView{AuthID: a.ID, Provider: "claude", Email: email, Name: accountName(a), Mode: coreauth.AuthUsageMode(a), State: string(StateOK), Windows: []Window{}}
		e := t.entries[a.ID]
		if e != nil {
			v.Plan = e.Plan
			v.Windows = append([]Window(nil), e.Windows...)
			v.MeasuredAt = timePtr(e.DataAt)
			if e.Error != "" {
				v.MeasureError = cleanErrorText(e.Error)
			}
			v.MeasureRetry = e.RetryAt
		}
		if rt := t.acct[a.ID]; rt != nil {
			v.State = string(rt.State)
			v.StateSince = timePtr(rt.Since)
			v.LimitedModels = rt.LimitedModels
			v.LoginProblem = rt.LoginProblem
			v.LoginHint = rt.LoginHint
			switch rt.State {
			case StateLimited:
				v.StateUntil = timePtr(rt.LimitedUntil)
			case StateOperable:
				if rt.Est != nil {
					v.Estimated = true
					v.Calibrated = rt.Est.Calibrated
					v.Windows = estimatedWindows(rt.Est, v.Windows)
					v.Paused = rt.Paused
					if rt.Paused {
						v.StateUntil = timePtr(pausedUntil(rt.Est))
					}
				}
			}
		} else if a.Disabled {
			v.State = string(StateDisabled)
		}
		ok, fail := h.outcomes(a.ID)
		v.LastSuccess = timePtr(ok)
		v.LastFailure = timePtr(fail)
		if a.LastError != nil && a.LastError.Message != "" {
			v.LastError = cleanErrorText(a.LastError.Message)
		} else if a.StatusMessage != "" && a.Status == coreauth.StatusError {
			v.LastError = cleanErrorText(a.StatusMessage)
		}
		v.TokenExpires = timePtr(tokenExpiry(a))
		out = append(out, v)
	}
	return out
}

// pausedUntil is the predicted reset that brings a paused account back: the reset of the
// windows over the pause cap (the later one when both are).
func pausedUntil(est *usageEstimate) time.Time {
	var until time.Time
	for _, w := range []windowEstimate{est.Short, est.Weekly} {
		if w.overCap(est.capFactor()) && w.ResetAt.After(until) {
			until = w.ResetAt
		}
	}
	return until
}

// testResult is the outcome of the minimal test call after a renewal.
type testResult struct {
	OK      bool   `json:"ok"`
	Model   string `json:"model"`
	Millis  int64  `json:"ms"`
	Message string `json:"message,omitempty"`
}

// TestCall sends the smallest possible request (max_tokens 1) through the given credential only.
func (t *Tracker) TestCall(ctx context.Context, authID string) (testResult, error) {
	t.mu.Lock()
	manager := t.manager
	if last, ok := t.lastTest[authID]; ok && t.now().Sub(last) < testGap {
		t.mu.Unlock()
		return testResult{}, fmt.Errorf("aguarde %ds para testar de novo", int((testGap - t.now().Sub(last)).Seconds()))
	}
	if t.lastTest == nil {
		t.lastTest = make(map[string]time.Time)
	}
	t.lastTest[authID] = t.now()
	t.mu.Unlock()
	if manager == nil {
		return testResult{}, fmt.Errorf("gerenciador de contas indisponível")
	}
	found := false
	for _, a := range manager.List() {
		if a != nil && a.ID == authID {
			found = true
			break
		}
	}
	if !found {
		return testResult{}, fmt.Errorf("conta não encontrada")
	}
	run := func(model string) (testResult, error) {
		payload := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":1,"messages":[{"role":"user","content":"ping"}]}`, model))
		req := cliproxyexecutor.Request{Model: model, Payload: payload, Format: sdktranslator.FormatClaude}
		opts := cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			ResponseFormat:  sdktranslator.FormatClaude,
			OriginalRequest: payload,
			Metadata: map[string]any{
				cliproxyexecutor.PinnedAuthMetadataKey:     authID,
				cliproxyexecutor.RequestedModelMetadataKey: model,
			},
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		start := time.Now()
		_, err := manager.Execute(cctx, []string{"claude"}, req, opts)
		res := testResult{Model: model, Millis: time.Since(start).Milliseconds()}
		if err != nil {
			res.Message = cleanErrorText(err.Error())
			return res, nil
		}
		res.OK = true
		return res, nil
	}
	res, err := run(testModel)
	if err == nil && !res.OK && strings.Contains(strings.ToLower(res.Message), "model") {
		res, err = run(testModelFallback)
	}
	return res, err
}

// AfterRenew is called once a browser login finished: it clears the account's cooldown and error
// state so the fresh credential is used at once, and makes the next round measure it again.
func (t *Tracker) AfterRenew(ctx context.Context, authID string) error {
	t.mu.Lock()
	manager := t.manager
	delete(t.backoff, authID)
	delete(t.lastFetch, authID)
	delete(t.acct, authID)
	if e := t.entries[authID]; e != nil {
		c := *e
		c.Error = ""
		c.RetryAt = nil
		t.entries[authID] = &c
	}
	t.mu.Unlock()
	if manager == nil {
		return nil
	}
	if _, _, err := manager.ResetQuota(ctx, authID); err != nil {
		return err
	}
	log.Infof("subsusage: account %s renewed: cooldown and error state cleared", authID)
	return nil
}

// MarkLoginStarted records when a browser login was started from the pages, so verify compares
// credential timestamps against the server clock instead of the browser's.
func (t *Tracker) MarkLoginStarted() {
	t.mu.Lock()
	t.loginStarted = t.now()
	t.mu.Unlock()
}

// LoginStartedAt returns the time of the last login started from the pages (zero when none).
func (t *Tracker) LoginStartedAt() time.Time {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.loginStarted
}

// RenewedSince lists the Claude credentials written at or after `since` (by a browser login),
// as auth ID -> e-mail.
func (t *Tracker) RenewedSince(since time.Time) map[string]string {
	t.mu.RLock()
	manager := t.manager
	t.mu.RUnlock()
	out := map[string]string{}
	if manager == nil {
		return out
	}
	for _, a := range manager.List() {
		if !isClaudeOAuth(a) {
			continue
		}
		at := a.LastRefreshedAt
		if a.Metadata != nil {
			if s, ok := a.Metadata["last_refresh"].(string); ok {
				if p, err := time.Parse(time.RFC3339, s); err == nil && p.After(at) {
					at = p
				}
			}
		}
		if !at.Before(since) {
			out[a.ID] = oauthEmail(a)
		}
	}
	return out
}
