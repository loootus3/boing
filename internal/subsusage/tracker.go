// Package subsusage polls the subscription usage windows of Claude and Codex OAuth
// credentials and exposes them to the soonest-reset selector and the local /usage page.
package subsusage

import (
	"context"
	"errors"
	"fmt"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/dnsfallback"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// loopTick is how often the poller checks which accounts are due (see isDue).
	loopTick        = 30 * time.Second
	minRefreshDelay = 20 * time.Second
	// staleAfter bounds how long windows from the last successful fetch are reused. It must
	// outlast maxBackoff so the last good windows survive a full rate-limit backoff.
	staleAfter     = 30 * time.Minute
	requestTimeout = 20 * time.Second
	// planTTL is how long a Claude plan read from the profile endpoint is reused.
	planTTL = 6 * time.Hour

	firstBackoff = 2 * time.Minute
	maxBackoff   = 15 * time.Minute

	// hotWindow is how long after a proxied request an account counts as in use.
	hotWindow = 15 * time.Minute
	// hotInterval and idleInterval are the minimum time between fetches of in-use and idle accounts.
	hotInterval  = 120 * time.Second
	idleInterval = 10 * time.Minute
	// nearInterval and farInterval replace hotInterval for in-use accounts at or above
	// nearPercent of any limit, and below farPercent of all of them (see hotIntervalFor).
	nearInterval = 60 * time.Second
	farInterval  = 180 * time.Second
	nearPercent  = 85.0
	farPercent   = 50.0
	// fetchGap is the pause between two sequential usage requests in one round.
	fetchGap = 2 * time.Second
)

// httpStatusError is returned by get for any non-200 response.
type httpStatusError struct{ Code int }

func (e *httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Code) }

func isRateLimited(err error) bool {
	var statusErr *httpStatusError
	return errors.As(err, &statusErr) && statusErr.Code == http.StatusTooManyRequests
}

// nextBackoff returns the wait after a rate-limit response: 2m first, then doubling up to 15m.
func nextBackoff(prev time.Duration) time.Duration {
	if prev <= 0 {
		return firstBackoff
	}
	next := prev * 2
	if next > maxBackoff {
		next = maxBackoff
	}
	return next
}

// backoffState tracks the rate-limit backoff of one credential.
type backoffState struct {
	step  time.Duration
	until time.Time
}

// cachedPlan is a plan name together with the time it was read.
type cachedPlan struct {
	plan string
	at   time.Time
}

// cachedBody is an upstream response body together with the time it was read.
type cachedBody struct {
	body []byte
	at   time.Time
}

// carryEntry copies the previous entry for a credential that is skipped while backing off.
// Windows older than staleAfter are dropped like in the failure path.
func carryEntry(prev *Entry, until, now time.Time) *Entry {
	e := *prev
	e.Windows = append([]Window(nil), prev.Windows...)
	if now.Sub(prev.DataAt) > staleAfter {
		e.Windows = nil
	}
	e.RetryAt = &until
	return &e
}

// Window is one usage window of a subscription.
type Window struct {
	Kind        string     `json:"kind"` // "short" (5h), "weekly", "monthly" or "model" (per-model weekly)
	Label       string     `json:"label"`
	UsedPercent float64    `json:"used_percent"`
	ResetAt     *time.Time `json:"reset_at,omitempty"`
	// DurationSec is the window length, used by the page to draw the even-pace marker.
	DurationSec int64 `json:"duration_sec,omitempty"`
	// FablePercent is the part of this (weekly) window spent on Fable, in % of the window;
	// FableLimitPercent is the use of Fable's own weekly allowance and FableAllowance that
	// allowance in % of the window. Set only when the API reports a Fable-scoped limit.
	FablePercent      *float64 `json:"fable_percent,omitempty"`
	FableLimitPercent *float64 `json:"fable_limit_percent,omitempty"`
	FableAllowance    *float64 `json:"fable_allowance,omitempty"`
	// FableResetAt is when Fable's own weekly allowance resets.
	FableResetAt *time.Time `json:"fable_reset_at,omitempty"`
	// Estimated marks a window estimated from the proxy's own requests because the measurement
	// is unavailable (account state "operable").
	Estimated bool `json:"estimated,omitempty"`
}

// Entry is the usage snapshot of one credential.
type Entry struct {
	AuthID    string    `json:"auth_id"`
	Provider  string    `json:"provider"`
	Email     string    `json:"email"`
	Plan      string    `json:"plan,omitempty"`
	Disabled  bool      `json:"disabled"`
	Windows   []Window  `json:"windows"`
	FetchedAt time.Time `json:"fetched_at"`
	DataAt    time.Time `json:"data_at"` // time of the last successful fetch backing Windows
	Error     string    `json:"error,omitempty"`
	Active    bool      `json:"active"` // next credential the soonest-reset selector will spend
	// Mode is the spending mode: "normal", "last" or "off" (see coreauth.MetadataUsageMode).
	Mode string `json:"mode"`
	// FableRank is the credential's position in the Fable 5.2 order (1 first), 0 when not in it.
	FableRank int `json:"fable_rank,omitempty"`
	// Name is the display name chosen on the /usage page (metadata MetadataUsageName), empty when unset.
	Name string `json:"name,omitempty"`
	// NeedsLogin is set when the provider rejected the stored token.
	NeedsLogin bool `json:"needs_login,omitempty"`
	// LimitReached is set when the upstream reports the subscription limit as reached.
	LimitReached bool `json:"limit_reached"`
	// RetryAt is set while the credential is backing off after an upstream rate limit.
	RetryAt *time.Time `json:"retry_at,omitempty"`
	// ResetCredits is the Claude reset-credit balance; nil when the account is not eligible.
	ResetCredits *ResetCredits `json:"reset_credits,omitempty"`
	// State is the account state (see AccountState); StateUntil ends a cooldown or, for a paused
	// operable account, is the predicted reset. Estimated is set when Windows are estimated
	// (operable) and EstimatedFrom is the last good measurement they start from. Paused is an
	// operable account out of the rotation (estimated over the pause cap).
	State         string     `json:"state,omitempty"`
	StateSince    *time.Time `json:"state_since,omitempty"`
	StateUntil    *time.Time `json:"state_until,omitempty"`
	Estimated     bool       `json:"estimated,omitempty"`
	EstimatedFrom *time.Time `json:"estimated_from,omitempty"`
	Paused        bool       `json:"paused,omitempty"`
	LoginProblem  string     `json:"login_problem,omitempty"`
}

// MetadataUsageName is the auth-file metadata key holding the account name chosen on the /usage page.
const MetadataUsageName = "usage_name"

// maxAccountName caps the display name, in characters.
const maxAccountName = 32

// cleanAccountName collapses whitespace and control characters into single spaces and reports whether
// the result fits maxAccountName.
func cleanAccountName(s string) (string, bool) {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	return s, utf8.RuneCountInString(s) <= maxAccountName
}

// accountName returns the stored display name of a credential, cleaned and capped.
func accountName(a *coreauth.Auth) string {
	if a == nil || a.Metadata == nil {
		return ""
	}
	v, _ := a.Metadata[MetadataUsageName].(string)
	s, ok := cleanAccountName(v)
	if !ok {
		s = string([]rune(s)[:maxAccountName])
	}
	return s
}

// weekly returns the main long window: weekly, or monthly for plans without one.
func (e *Entry) weekly() *Window {
	for _, kind := range []string{"weekly", "monthly"} {
		for i := range e.Windows {
			if e.Windows[i].Kind == kind {
				return &e.Windows[i]
			}
		}
	}
	return nil
}

// spendByLead is how long before an expiring reset credit the account should be spent down: the
// credit must still be usable when the account runs dry.
const spendByLead = 30 * time.Minute

// spendBy is the deadline by which an account's quota is worth spending: normally its weekly
// reset, earlier when a weekly or full reset credit expires before it (once the credit is gone
// the quota behind it can no longer be refilled). Zero when resetAt is unknown.
func spendBy(rc *ResetCredits, resetAt, now time.Time) time.Time {
	if rc == nil || resetAt.IsZero() {
		return resetAt
	}
	var earliest time.Time
	for _, o := range rc.Options {
		if (o.Kind != "weekly" && o.Kind != "full") || o.Available <= 0 || o.ExpiresAt == nil {
			continue
		}
		if earliest.IsZero() || o.ExpiresAt.Before(earliest) {
			earliest = *o.ExpiresAt
		}
	}
	if earliest.IsZero() {
		return resetAt
	}
	if by := earliest.Add(-spendByLead); by.After(now) && by.Before(resetAt) {
		return by
	}
	return resetAt
}

func (e *Entry) resetInfo() coreauth.ResetInfo { return e.resetInfoAt(time.Now()) }

func (e *Entry) resetInfoAt(now time.Time) coreauth.ResetInfo {
	info := coreauth.ResetInfo{Exhausted: e.LimitReached}
	for _, w := range e.Windows {
		// A window whose reset time has passed is no longer exhausted.
		// Per-model windows (e.g. Opus only) do not block the whole account.
		if w.Kind != "model" && w.UsedPercent >= 100 && (w.ResetAt == nil || w.ResetAt.After(now)) {
			info.Exhausted = true
			if w.ResetAt != nil && w.ResetAt.After(info.FreeAt) {
				info.FreeAt = *w.ResetAt
			}
		}
	}
	if w := e.weekly(); w != nil {
		if w.ResetAt != nil {
			info.ResetAt = *w.ResetAt
		}
		if w.FableLimitPercent != nil && *w.FableLimitPercent >= 100 && (w.FableResetAt == nil || w.FableResetAt.After(now)) {
			info.FableExhausted = true
		}
	}
	info.SpendBy = spendBy(e.ResetCredits, info.ResetAt, now)
	return info
}

// anchorInfo builds ResetInfo from the last good measurement when the entry is missing or stale
// (usage endpoint backing off, restart), so a window known to be full stays exhausted until its
// reset. It never sets Paused. ok is false when the anchor says nothing useful.
func anchorInfo(anc anchorRec, now time.Time) (coreauth.ResetInfo, bool) {
	var info coreauth.ResetInfo
	future := func(unix int64) (time.Time, bool) {
		at := time.Unix(unix, 0)
		return at, unix > 0 && at.After(now)
	}
	if at, ok := future(anc.WeeklyReset); ok {
		info.ResetAt = at
		info.SpendBy = at
	}
	full := func(used *float64, reset int64) {
		if at, ok := future(reset); ok && used != nil && *used >= 100 {
			info.Exhausted = true
			if at.After(info.FreeAt) {
				info.FreeAt = at
			}
		}
	}
	full(anc.Short, anc.ShortReset)
	full(anc.Weekly, anc.WeeklyReset)
	if _, ok := future(anc.FableReset); ok && anc.Fable != nil && *anc.Fable >= 100 {
		info.FableExhausted = true
	}
	return info, !info.ResetAt.IsZero() || info.Exhausted || info.FableExhausted
}

// Tracker periodically fetches usage for all Claude and Codex credentials.
type Tracker struct {
	mu          sync.RWMutex
	manager     *coreauth.Manager
	entries     map[string]*Entry
	lastRefresh time.Time
	refreshMu   sync.Mutex
	client      *http.Client
	startOnce   sync.Once
	// cooldownCleared maps auth ID -> last time clearStaleCooldowns cleared it; guarded by mu.
	cooldownCleared map[string]time.Time
	// backoff and plans are keyed by auth ID and guarded by mu.
	backoff map[string]backoffState
	// claudeBackoff is the shared backoff of the Claude usage endpoint, whose 429 limit applies
	// to this client as a whole, not to one account. While until is in the future no Claude
	// usage is fetched; once it passed with step > 0 only one account probes, and a success
	// clears it. Guarded by mu.
	claudeBackoff backoffState
	plans         map[string]cachedPlan
	// lastFetch holds the time of the last fetch attempt per auth ID, guarded by mu.
	lastFetch map[string]time.Time
	// rawUsage holds the last successful Claude usage body per auth ID, guarded by mu.
	rawUsage map[string]cachedBody
	// resetLocks serializes reset-credit redemptions per auth ID; resetPending holds the
	// idempotency key of an unsettled redemption. Both guarded by mu.
	// lastManual is the time of the last RefreshNow, guarded by mu.
	lastManual   time.Time
	resetLocks   map[string]*sync.Mutex
	resetPending map[string]string

	// acct holds the computed account states (see accounts.go), calib the cached usage
	// calibrations, lastTest the last test call per auth ID, ccEmail the cached e-mail of the
	// local Claude Code login. All guarded by mu.
	acct      map[string]*acctRuntime
	calib     map[string]calibCache
	lastTest  map[string]time.Time
	ccEmail   string
	ccEmailAt time.Time
	// loginStarted is when the last browser login was started from the pages; guarded by mu.
	loginStarted time.Time

	// Test seams; nil means the production implementation.
	history    *History
	fetchFn    func(ctx context.Context, a *coreauth.Auth) (*Entry, error)
	nowFn      func() time.Time
	pauseFn    func(ctx context.Context, d time.Duration) error
	lastUsedFn func(authID string) time.Time
}

var defaultTracker = &Tracker{
	entries: make(map[string]*Entry),
	client:  &http.Client{Timeout: requestTimeout, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, DialContext: dnsfallback.Shared().DialContext}},
}

// Default returns the process-wide tracker.
func Default() *Tracker { return defaultTracker }

// Start binds the tracker to an auth manager and starts the poll loop once per process.
func (t *Tracker) Start(manager *coreauth.Manager) {
	if manager == nil {
		return
	}
	t.mu.Lock()
	t.manager = manager
	t.mu.Unlock()
	t.startOnce.Do(func() {
		coreauth.SetResetInfoProvider(t.lookup)
		go t.loop()
	})
}

func (t *Tracker) lookup(authID string) (coreauth.ResetInfo, bool) {
	now := t.now()
	t.mu.RLock()
	defer t.mu.RUnlock()
	e := t.entries[authID]
	// An operable account is routed on its estimate: paused when over the cap, exhausted at 100%.
	if rt := t.acct[authID]; rt != nil && rt.State == StateOperable && rt.Est != nil {
		info := coreauth.ResetInfo{ResetAt: rt.Est.Weekly.ResetAt, Exhausted: rt.Est.peak() >= 100, Paused: rt.Paused}
		info.SpendBy = info.ResetAt
		if info.Exhausted {
			for _, w := range []windowEstimate{rt.Est.Short, rt.Est.Weekly} {
				if w.Used >= 100 && w.ResetAt.After(info.FreeAt) {
					info.FreeAt = w.ResetAt
				}
			}
		}
		if e != nil {
			info.SpendBy = spendBy(e.ResetCredits, info.ResetAt, now)
		}
		// The estimate has no Fable figure: it comes from the last measurement.
		if anc, ok := t.hist().anchor(authID); ok && anc.Fable != nil && *anc.Fable >= 100 && time.Unix(anc.FableReset, 0).After(now) {
			info.FableExhausted = true
		}
		return info, true
	}
	if e == nil || len(e.Windows) == 0 || now.Sub(e.DataAt) > staleAfter {
		// No usable measurement: fall back on the last anchor so a full window stays exhausted.
		if anc, ok := t.hist().anchor(authID); ok {
			return anchorInfo(anc, now)
		}
		return coreauth.ResetInfo{}, false
	}
	return e.resetInfoAt(now), true
}

func (t *Tracker) loop() {
	// Give the auth manager a moment to load credentials from disk.
	time.Sleep(3 * time.Second)
	for {
		t.Refresh(context.Background(), true)
		time.Sleep(loopTick)
	}
}

func (t *Tracker) now() time.Time {
	if t.nowFn != nil {
		return t.nowFn()
	}
	return time.Now()
}

func (t *Tracker) doFetch(ctx context.Context, a *coreauth.Auth) (*Entry, error) {
	if t.fetchFn != nil {
		return t.fetchFn(ctx, a)
	}
	return t.fetch(ctx, a)
}

func (t *Tracker) pause(ctx context.Context, d time.Duration) error {
	if t.pauseFn != nil {
		return t.pauseFn(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (t *Tracker) lastUsed(authID string) time.Time {
	if t.lastUsedFn != nil {
		return t.lastUsedFn(authID)
	}
	return defaultHistory.LastUsed(authID)
}

// isHot reports whether an account is in use: it served a proxied request recently or it is
// the account the selector spends next.
func isHot(lastUsed time.Time, active bool, now time.Time) bool {
	return active || (!lastUsed.IsZero() && now.Sub(lastUsed) <= hotWindow)
}

// retriesFast reports whether a previous entry without windows failed transiently (no error,
// a 429, or a network error), so the account is worth retrying on the hot interval. Login and
// other HTTP errors will not fix themselves and keep the idle interval.
func retriesFast(prev *Entry) bool {
	if prev == nil || len(prev.Windows) > 0 {
		return false
	}
	switch {
	case prev.Error == "", prev.Error == "HTTP 429":
		return true
	case prev.NeedsLogin, prev.Error == "sem access token", strings.HasPrefix(prev.Error, "HTTP "):
		return false
	}
	return true
}

// isDue reports whether an account should be fetched now. hasEntry is false for accounts
// that were never fetched; those are always due. fastRetry (see retriesFast) makes an idle
// account use the hot interval.
func isDue(hasEntry, fastRetry, hot bool, hotEvery time.Duration, lastFetch, now time.Time) bool {
	if !hasEntry {
		return true
	}
	interval := idleInterval
	if hot || fastRetry {
		interval = hotEvery
	}
	return now.Sub(lastFetch) >= interval
}

// hotIntervalFor adapts the in-use poll interval to how close the account is to a limit: an
// account about to run out is polled every nearInterval so routing switches promptly, one far
// from every limit (or already out, waiting for a known reset) every farInterval. Over a few
// accounts this keeps roughly the request rate of a flat hotInterval.
func hotIntervalFor(e *Entry) time.Duration {
	if e == nil || len(e.Windows) == 0 {
		return hotInterval
	}
	shared, fable := 0.0, 0.0
	for _, w := range e.Windows {
		if w.Kind == "short" || w.Kind == "weekly" || w.Kind == "monthly" {
			shared = max(shared, w.UsedPercent)
		}
		if w.FableLimitPercent != nil {
			fable = max(fable, *w.FableLimitPercent)
		}
	}
	// A full shared window means waiting for a known reset. A full Fable allowance only blocks
	// Fable, so it must not hide how close the shared windows are.
	if shared >= 100 {
		return farInterval
	}
	peak := shared
	if fable < 100 {
		peak = max(shared, fable)
	}
	switch {
	case peak >= nearPercent:
		return nearInterval
	case peak < farPercent:
		return farInterval
	}
	return hotInterval
}

// Refresh fetches usage for the tracked credentials that are due. Accounts in use are polled
// every hotInterval, idle ones every idleInterval, one request at a time. Without force,
// refreshes closer together than minRefreshDelay are skipped.
func (t *Tracker) Refresh(ctx context.Context, force bool) {
	t.mu.RLock()
	manager := t.manager
	t.mu.RUnlock()
	if manager == nil {
		return
	}
	t.refreshAuths(ctx, force, trackedAuths(manager.List()))
}

func (t *Tracker) refreshAuths(ctx context.Context, force bool, auths []*coreauth.Auth) {
	t.refreshAuthsMode(ctx, force, false, auths)
}

// manualRefreshGap is the minimum time between two manual refreshes, which fetch every account.
const manualRefreshGap = 60 * time.Second

// RefreshNow fetches every tracked account at once, ignoring the poll intervals, for the page's
// refresh button. Accounts backing off after a 429 are still skipped. It returns false, with the
// time the next one is allowed, when the last manual refresh was under manualRefreshGap ago.
func (t *Tracker) RefreshNow(ctx context.Context) (bool, time.Time) {
	t.mu.Lock()
	manager := t.manager
	now := t.now()
	if next := t.lastManual.Add(manualRefreshGap); now.Before(next) {
		t.mu.Unlock()
		return false, next
	}
	t.lastManual = now
	t.mu.Unlock()
	if manager == nil {
		return true, now.Add(manualRefreshGap)
	}
	t.refreshAuthsMode(ctx, true, true, trackedAuths(manager.List()))
	return true, now.Add(manualRefreshGap)
}

// refreshAuthsMode is refreshAuths; with all set, every account not backing off is due.
func (t *Tracker) refreshAuthsMode(ctx context.Context, force, all bool, auths []*coreauth.Auth) {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()

	startedAt := t.now()
	if !force && startedAt.Sub(t.lastRefresh) < minRefreshDelay && !t.hasNewAuths(auths) {
		return
	}
	// Order first: it reads entries through t.lookup, which takes its own read lock.
	groups := t.orderedGroups(auths, startedAt)

	type pending struct {
		auth *coreauth.Auth
		hot  bool
	}
	results := make(map[string]*Entry, len(auths))
	skipped := make(map[string]time.Time)
	var due []pending

	t.mu.RLock()
	active := t.activeIDsLocked(groups)
	claudeBack := t.claudeBackoff
	for _, a := range auths {
		if a.Disabled {
			continue
		}
		prev, hasPrev := t.entries[a.ID]
		if b, ok := t.backoff[a.ID]; ok && startedAt.Before(b.until) {
			skipped[a.ID] = b.until
			continue
		}
		if isClaudeProvider(a) && startedAt.Before(claudeBack.until) {
			skipped[a.ID] = claudeBack.until
			continue
		}
		hot := isHot(t.lastUsed(a.ID), active[a.ID], startedAt)
		if !all && !isDue(hasPrev, hasPrev && retriesFast(prev), hot, hotIntervalFor(prev), t.lastFetch[a.ID], startedAt) {
			results[a.ID] = prev
			continue
		}
		due = append(due, pending{auth: a, hot: hot})
	}
	t.mu.RUnlock()
	sort.SliceStable(due, func(i, j int) bool { return due[i].hot && !due[j].hot })

	fetched := make(map[string]*Entry, len(due))
	errs := make(map[string]error)
	attempted := make(map[string]time.Time, len(due))
	var rest []pending
	// After a Claude 429 the shared backoff has expired but nothing proved the limit gone: only
	// one Claude account (the first due, hot ones first) probes; the others wait for its success.
	claudeBlocked := false
	if claudeBack.step > 0 {
		probing := false
		kept := due[:0:0]
		for _, p := range due {
			if isClaudeProvider(p.auth) {
				if probing {
					rest = append(rest, p)
					continue
				}
				probing = true
			}
			kept = append(kept, p)
		}
		due = kept
	}
	claudeRate := make(map[string]bool)
	attemptedAny := false
	for i, p := range due {
		if claudeBlocked && isClaudeProvider(p.auth) {
			rest = append(rest, p)
			continue
		}
		if attemptedAny {
			if err := t.pause(ctx, fetchGap); err != nil {
				rest = append(rest, due[i:]...)
				break
			}
		}
		attemptedAny = true
		entry, err := t.doFetch(ctx, p.auth)
		attempted[p.auth.ID] = t.now()
		fetched[p.auth.ID] = entry
		if err != nil {
			errs[p.auth.ID] = err
			if isRateLimited(err) {
				if isClaudeProvider(p.auth) {
					// The Claude limit is per client: the other Claude accounts would 429 too, but
					// Codex has its own limit and still runs this round.
					claudeRate[p.auth.ID] = true
					claudeBlocked = true
					continue
				}
				// The limit looks per client: stop the round and leave the rest untouched.
				rest = append(rest, due[i+1:]...)
				break
			}
		}
	}

	// Accounts the proxy paused after a shared-limit 429 come back as soon as fresh usage shows
	// room again (e.g. a reset used on claude.ai), instead of waiting for the full cooldown.
	t.clearStaleCooldowns(ctx, auths, fetched, startedAt)

	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if t.backoff == nil {
		t.backoff = make(map[string]backoffState)
	}
	if t.lastFetch == nil {
		t.lastFetch = make(map[string]time.Time)
	}
	for id, at := range attempted {
		t.lastFetch[id] = at
	}
	for id, e := range fetched {
		// Keep the last good windows when a fetch fails transiently.
		if e.Error != "" {
			if prev, ok := t.entries[id]; ok && len(prev.Windows) > 0 && now.Sub(prev.DataAt) <= staleAfter {
				e.Windows = prev.Windows
				e.DataAt = prev.DataAt
				e.LimitReached = prev.LimitReached
				e.ResetCredits = prev.ResetCredits
				if e.Plan == "" {
					e.Plan = prev.Plan
				}
			}
		}
		// A Claude probe that failed without a 429 says nothing about the shared limit: drop the shared
		// backoff so a hot account failing for another reason cannot keep the others from being fetched.
		if err := errs[id]; err != nil && !claudeRate[id] && e.Provider == "claude" {
			t.claudeBackoff = backoffState{}
		}
		switch err := errs[id]; {
		case err == nil:
			delete(t.backoff, id)
			if e.Provider == "claude" {
				t.claudeBackoff = backoffState{}
			}
		case claudeRate[id]:
			step := nextBackoff(t.claudeBackoff.step)
			until := now.Add(step)
			t.claudeBackoff = backoffState{step: step, until: until}
			e.RetryAt = &until
		case isRateLimited(err):
			step := nextBackoff(t.backoff[id].step)
			until := now.Add(step)
			t.backoff[id] = backoffState{step: step, until: until}
			e.RetryAt = &until
		}
		results[id] = e
	}
	// Due accounts the round never reached keep their previous entry.
	for _, p := range rest {
		id := p.auth.ID
		if prev, ok := t.entries[id]; ok {
			results[id] = prev
			continue
		}
		e := &Entry{AuthID: id, Provider: strings.ToLower(p.auth.Provider), FetchedAt: now}
		_, e.Email = p.auth.AccountInfo()
		results[id] = e
	}
	// Credentials still backing off are not fetched: reuse their previous entry.
	for id, until := range skipped {
		var sk *coreauth.Auth
		for _, a := range auths {
			if a.ID == id {
				sk = a
				break
			}
		}
		if prev, ok := t.entries[id]; ok {
			results[id] = carryEntry(prev, until, now)
			continue
		}
		u := until
		e := &Entry{AuthID: id, Provider: strings.ToLower(sk.Provider), FetchedAt: now, Error: "HTTP 429", RetryAt: &u}
		_, e.Email = sk.AccountInfo()
		results[id] = e
	}
	t.entries = results
	for id := range t.rawUsage {
		if _, ok := results[id]; !ok {
			delete(t.rawUsage, id)
		}
	}
	t.lastRefresh = now
	for _, e := range fetched {
		t.hist().recordQuota(e, now)
		t.hist().recordAnchor(e, now)
	}
	t.updateStatesLocked(auths, now)
}

func isClaudeProvider(a *coreauth.Auth) bool { return strings.EqualFold(a.Provider, "claude") }

func (t *Tracker) hasNewAuths(auths []*coreauth.Auth) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, a := range auths {
		if _, ok := t.entries[a.ID]; !ok {
			return true
		}
	}
	return false
}

func trackedAuths(all []*coreauth.Auth) []*coreauth.Auth {
	out := make([]*coreauth.Auth, 0, len(all))
	for _, a := range all {
		if a == nil {
			continue
		}
		// Only subscription logins: AccountInfo returns the key itself for API-key credentials.
		if a.AuthKind() != coreauth.AuthKindOAuth {
			continue
		}
		switch strings.ToLower(a.Provider) {
		case "claude", "codex":
			if _, email := a.AccountInfo(); email != "" || coreauth.AuthAccessToken(a) != "" {
				out = append(out, a)
			}
		}
	}
	return out
}

// Snapshot returns all entries ordered for display: Claude first, then Codex, each in the
// order the soonest-reset selector would spend them.
func (t *Tracker) Snapshot() []Entry {
	t.mu.RLock()
	manager := t.manager
	t.mu.RUnlock()
	if manager == nil {
		return nil
	}
	auths := trackedAuths(manager.List())
	now := time.Now()

	// Order first: SortBySoonestReset reads entries through t.lookup, which takes its own
	// read lock. Holding t.mu here would nest read locks and can deadlock with Refresh.
	providers := []string{"claude", "codex"}
	groups := t.orderedGroups(auths, now)

	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]Entry, 0, len(auths))
	for _, provider := range providers {
		ordered := groups[provider]
		activeSet := false
		for _, a := range ordered {
			var e Entry
			if cached, ok := t.entries[a.ID]; ok {
				e = *cached
				e.Windows = append([]Window(nil), cached.Windows...)
			} else {
				e = Entry{AuthID: a.ID, Provider: provider}
			}
			_, e.Email = a.AccountInfo()
			if e.Email == "" {
				e.Email = a.Label
			}
			e.Disabled = a.Disabled
			e.Mode = coreauth.AuthUsageMode(a)
			e.FableRank = fableRankOf(a)
			e.Name = accountName(a)
			e.NeedsLogin = strings.Contains(e.Error, "HTTP 401") || strings.Contains(strings.ToLower(a.StatusMessage), "invalid_grant")
			if rt := t.acct[a.ID]; rt != nil {
				e.State = string(rt.State)
				e.StateSince = timePtr(rt.Since)
				e.LoginProblem = rt.LoginProblem
				// The account state already waits loginGrace before asking for a new login, so a single
				// failed refresh or 401 does not flag the card.
				e.NeedsLogin = rt.State == StateReconnect
				switch rt.State {
				case StateLimited:
					e.StateUntil = timePtr(rt.LimitedUntil)
				case StateOperable:
					if rt.Est != nil {
						e.Estimated = true
						e.EstimatedFrom = timePtr(rt.Est.From)
						e.Windows = estimatedWindows(rt.Est, e.Windows)
						e.Paused = rt.Paused
						if rt.Paused {
							e.StateUntil = timePtr(pausedUntil(rt.Est))
						}
					}
				}
			}
			if !activeSet && !a.Disabled && e.Mode != coreauth.UsageModeOff && !e.NeedsLogin && !e.Paused && !e.resetInfo().Exhausted {
				e.Active = true
				activeSet = true
			}
			out = append(out, e)
		}
	}
	return out
}

// orderedGroups returns the auths per provider in the order the selector would spend them.
// It must not be called with t.mu held.
func (t *Tracker) orderedGroups(auths []*coreauth.Auth, now time.Time) map[string][]*coreauth.Auth {
	providers := []string{"claude", "codex"}
	groups := make(map[string][]*coreauth.Auth, len(providers))
	for _, provider := range providers {
		var group []*coreauth.Auth
		for _, a := range auths {
			if strings.EqualFold(a.Provider, provider) {
				group = append(group, a)
			}
		}
		sort.SliceStable(group, func(i, j int) bool { return group[i].ID < group[j].ID })
		ordered := coreauth.SortBySoonestReset(group, now)
		// Normal accounts are spent before "last" ones; "off" accounts are never spent.
		sort.SliceStable(ordered, func(i, j int) bool {
			return modeRank(coreauth.AuthUsageMode(ordered[i])) < modeRank(coreauth.AuthUsageMode(ordered[j]))
		})
		groups[provider] = ordered
	}
	return groups
}

// canBeActive reports whether the account may be marked as the next one to be spent.
// NeedsLogin is derived here so callers can pass an entry that does not have it set yet.
func canBeActive(a *coreauth.Auth, e *Entry) bool {
	needsLogin := strings.Contains(e.Error, "HTTP 401") || strings.Contains(strings.ToLower(a.StatusMessage), "invalid_grant")
	return !a.Disabled && coreauth.AuthUsageMode(a) != coreauth.UsageModeOff && !needsLogin && !e.resetInfo().Exhausted
}

// activeIDsLocked returns the first spendable account of each provider. t.mu must be held.
func (t *Tracker) activeIDsLocked(groups map[string][]*coreauth.Auth) map[string]bool {
	active := make(map[string]bool, len(groups))
	for _, ordered := range groups {
		for _, a := range ordered {
			e := t.entries[a.ID]
			if e == nil {
				e = &Entry{}
			}
			if rt := t.acct[a.ID]; rt != nil && rt.Paused {
				continue
			}
			if canBeActive(a, e) {
				active[a.ID] = true
				break
			}
		}
	}
	return active
}

func modeRank(mode string) int {
	switch mode {
	case coreauth.UsageModeLast:
		return 1
	case coreauth.UsageModeOff:
		return 2
	}
	return 0
}

func (t *Tracker) fetch(ctx context.Context, a *coreauth.Auth) (*Entry, error) {
	entry := &Entry{AuthID: a.ID, Provider: strings.ToLower(a.Provider), FetchedAt: time.Now()}
	_, entry.Email = a.AccountInfo()
	token := coreauth.AuthAccessToken(a)
	if token == "" {
		entry.Error = "sem access token"
		return entry, errors.New(entry.Error)
	}
	var err error
	switch entry.Provider {
	case "claude":
		err = t.fetchClaude(ctx, a.ID, token, entry)
	case "codex":
		err = t.fetchCodex(ctx, token, codexAccountID(a), entry)
	}
	if err == nil {
		entry.DataAt = entry.FetchedAt
	} else {
		entry.Error = err.Error()
		log.WithField("provider", entry.Provider).Debugf("subsusage: fetch failed: %v", err)
	}
	return entry, err
}

// cachedPlanOf returns the cached plan of an auth and when it was read.
func (t *Tracker) cachedPlanOf(authID string) (cachedPlan, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	c, ok := t.plans[authID]
	return c, ok
}

func (t *Tracker) storePlan(authID, plan string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.plans == nil {
		t.plans = make(map[string]cachedPlan)
	}
	t.plans[authID] = cachedPlan{plan: plan, at: time.Now()}
}

func (t *Tracker) storeRawUsage(authID string, body []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.rawUsage == nil {
		t.rawUsage = make(map[string]cachedBody)
	}
	t.rawUsage[authID] = cachedBody{body: body, at: t.now()}
}

// CachedAPICall answers a management api-call for a Claude account's usage with the last body
// the tracker fetched for that account. Clients that poll every account through the management
// API (T3 Code's CLIProxyAPI hub) then add no requests to the rate-limited usage endpoint. Only a
// GET of the exact URL the tracker polls is answered, and only while the copy is under
// staleAfter old; anything else returns false and goes upstream.
func (t *Tracker) CachedAPICall(a *coreauth.Auth, method string, target *url.URL) ([]byte, bool) {
	if a == nil || target == nil || method != http.MethodGet || !strings.EqualFold(a.Provider, "claude") {
		return nil, false
	}
	if !strings.EqualFold(target.Scheme, claudeUsageTarget.Scheme) || !strings.EqualFold(target.Host, claudeUsageTarget.Host) ||
		target.Path != claudeUsageTarget.Path || target.RawQuery != "" || target.User != nil {
		return nil, false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	c, ok := t.rawUsage[a.ID]
	if !ok || t.now().Sub(c.at) > staleAfter {
		return nil, false
	}
	return c.body, true
}

func metaString(a *coreauth.Auth, key string) string {
	if a == nil || a.Metadata == nil {
		return ""
	}
	if v, ok := a.Metadata[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func (t *Tracker) get(ctx context.Context, url string, headers map[string]string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("subsusage: close body: %v", errClose)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &httpStatusError{Code: resp.StatusCode}
	}
	return body, nil
}
