package subsusage

import (
	"math"
	"sort"
	"time"
)

// Usage estimates for accounts whose usage measurement is unavailable (state "operable", see
// accounts.go). The estimate starts from the last good measurement and adds what the proxy spent
// on the account since then, converted from list-price dollars to window percent by a factor
// calibrated on earlier measurements of the same account.

const (
	shortWindow  = 5 * time.Hour
	weeklyWindow = 7 * 24 * time.Hour

	// defaultShortFactor and defaultWeeklyFactor are the conservative % of the window per USD of
	// list price used when an account has no calibration. They sit above the 90th percentile
	// measured on this proxy's history (5h: p50 0.14, p90 0.27; weekly: p50 0.044, p90 0.091), so
	// an uncalibrated estimate errs on the high side.
	defaultShortFactor  = 0.30
	defaultWeeklyFactor = 0.10

	// calibration pairs: two good measurements this far apart, with at least calibMinCost USD
	// spent and calibMinDelta percent used between them, give one %/USD ratio.
	calibMinCost  = 3.0
	calibMinDelta = 1.0
	calibMinPairs = 3
	calibMaxPairs = 12
)

var (
	shortPairSpan  = [2]time.Duration{2 * time.Hour, 4 * time.Hour}
	weeklyPairSpan = [2]time.Duration{8 * time.Hour, 30 * time.Hour}
)

// anchorRec is the last good usage measurement of a credential: used percent and reset time
// (unix s) of the 5h and weekly windows at T.
type anchorRec struct {
	T           int64    `json:"t"`
	Short       *float64 `json:"s,omitempty"`
	Weekly      *float64 `json:"w,omitempty"`
	ShortReset  int64    `json:"sr,omitempty"`
	WeeklyReset int64    `json:"wr,omitempty"`
	// Fable and FableReset are the use (%) and reset time (unix s) of Fable's own weekly
	// allowance, kept so its exhaustion survives losing the entry (operable, backoff, restart).
	Fable      *float64 `json:"f,omitempty"`
	FableReset int64    `json:"fr,omitempty"`
}

// anchorFromEntry builds the anchor of a freshly and successfully fetched entry.
func anchorFromEntry(e *Entry, now time.Time) *anchorRec {
	if e == nil || e.Error != "" || len(e.Windows) == 0 {
		return nil
	}
	a := &anchorRec{T: now.Unix()}
	for _, w := range e.Windows {
		v := w.UsedPercent
		switch w.Kind {
		case "short":
			if a.Short == nil {
				a.Short = &v
				if w.ResetAt != nil {
					a.ShortReset = w.ResetAt.Unix()
				}
			}
		case "weekly", "monthly":
			if a.Weekly == nil {
				a.Weekly = &v
				if w.ResetAt != nil {
					a.WeeklyReset = w.ResetAt.Unix()
				}
				if w.FableLimitPercent != nil {
					f := *w.FableLimitPercent
					a.Fable = &f
					if w.FableResetAt != nil {
						a.FableReset = w.FableResetAt.Unix()
					}
				}
			}
		}
	}
	if a.Short == nil && a.Weekly == nil {
		return nil
	}
	return a
}

// recordAnchor stores the last good measurement of a freshly fetched entry.
func (h *History) recordAnchor(e *Entry, now time.Time) {
	a := anchorFromEntry(e, now)
	if a == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.data.Anchors == nil {
		h.data.Anchors = make(map[string]*anchorRec)
	}
	h.data.Anchors[e.AuthID] = a
	h.dirty = true
}

// anchor returns a copy of the last good measurement of a credential.
func (h *History) anchor(authID string) (anchorRec, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.data.Anchors[authID]
	if a == nil {
		return anchorRec{}, false
	}
	return *a, true
}

// recordOutcomeLocked remembers when a credential last served a request successfully or not.
func (h *History) recordOutcomeLocked(authID string, at time.Time, failed bool) {
	m := &h.lastOK
	if failed {
		m = &h.lastFail
	}
	if *m == nil {
		*m = make(map[string]time.Time)
	}
	if at.After((*m)[authID]) {
		(*m)[authID] = at
	}
}

// outcomes returns the last successful and the last failed proxied request of a credential.
func (h *History) outcomes(authID string) (ok, fail time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastOK[authID], h.lastFail[authID]
}

// hourCost is the list-price cost (USD) of one hour of requests.
func hourCost(st *hourStat) float64 {
	if st == nil {
		return 0
	}
	total := 0.0
	for key, ms := range st.Models {
		if c, ok := priceOf(key, ms); ok {
			total += c.Total
		}
	}
	return total
}

// costBetweenLocked is the list-price cost of a credential's requests in [from, to). Requests are
// only known by the hour, so a partly covered hour counts in proportion; the hour holding `now`
// counts as spread over the part of it that has passed.
func costBetweenLocked(hours map[int64]*hourStat, from, to, now time.Time) float64 {
	if !to.After(from) {
		return 0
	}
	total := 0.0
	for hour, st := range hours {
		hs := time.Unix(hour, 0)
		he := hs.Add(time.Hour)
		lo, hi := from, to
		if hs.After(lo) {
			lo = hs
		}
		if he.Before(hi) {
			hi = he
		}
		if !hi.After(lo) {
			continue
		}
		end := he
		if now.Before(end) {
			end = now
		}
		span := end.Sub(hs)
		if span <= 0 {
			continue
		}
		frac := float64(hi.Sub(lo)) / float64(span)
		if frac > 1 {
			frac = 1
		}
		total += hourCost(st) * frac
	}
	return total
}

// costSince returns the list-price cost of a credential's requests from `from` until now.
func (h *History) costSince(authID string, from, now time.Time) float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return costBetweenLocked(h.data.Hours[authID], from, now, now)
}

// calibration is the %/USD factor of a credential's 5h and weekly windows.
type calibration struct {
	Short, Weekly           float64
	ShortOK, WeeklyOK       bool // calibrated from at least calibMinPairs measurement pairs
	ShortPairs, WeeklyPairs int
}

// factors returns the factors to use, falling back to the conservative defaults.
func (c calibration) factors() (short, weekly float64) {
	short, weekly = defaultShortFactor, defaultWeeklyFactor
	if c.ShortOK {
		short = c.Short
	}
	if c.WeeklyOK {
		weekly = c.Weekly
	}
	return short, weekly
}

// calibrate derives a credential's %/USD factors from its stored measurements and request costs.
func (h *History) calibrate(authID string, now time.Time) calibration {
	h.mu.Lock()
	defer h.mu.Unlock()
	points := h.data.Quota[authID]
	hours := h.data.Hours[authID]
	var c calibration
	c.Short, c.ShortPairs = calibrateRatios(points, hours, func(p quotaPoint) *float64 { return p.Short }, shortPairSpan, now)
	c.Weekly, c.WeeklyPairs = calibrateRatios(points, hours, func(p quotaPoint) *float64 { return p.Weekly }, weeklyPairSpan, now)
	c.ShortOK = c.ShortPairs >= calibMinPairs
	c.WeeklyOK = c.WeeklyPairs >= calibMinPairs
	return c
}

// calibrateRatios walks consecutive measurement pairs `span` apart inside one window period (the
// remaining percent never rises between them) and returns the 75th percentile of the most recent
// %/USD ratios, a little above the median so the estimate errs high, with the number of pairs.
func calibrateRatios(points []quotaPoint, hours map[int64]*hourStat, get func(quotaPoint) *float64, span [2]time.Duration, now time.Time) (float64, int) {
	var ratios []float64
	for i := 0; i < len(points); i++ {
		a := get(points[i])
		if a == nil {
			continue
		}
		for j := i + 1; j < len(points); j++ {
			dt := time.Duration(points[j].T-points[i].T) * time.Second
			if dt < span[0] {
				continue
			}
			if dt > span[1] {
				break
			}
			b := get(points[j])
			if b == nil || *b > *a+0.5 { // a reset in between
				break
			}
			cost := costBetweenLocked(hours, time.Unix(points[i].T, 0), time.Unix(points[j].T, 0), now)
			if cost >= calibMinCost && *a-*b >= calibMinDelta {
				ratios = append(ratios, (*a-*b)/cost)
			}
			i = j - 1
			break
		}
	}
	if len(ratios) > calibMaxPairs {
		ratios = ratios[len(ratios)-calibMaxPairs:]
	}
	n := len(ratios)
	if n == 0 {
		return 0, 0
	}
	sort.Float64s(ratios)
	return ratios[(n-1)*3/4], n
}

// windowEstimate is the estimated use of one window.
type windowEstimate struct {
	Used float64
	// Base is the part of Used that was measured (the anchor's used %), as opposed to the part
	// estimated from the cost spent since.
	Base    float64
	ResetAt time.Time // zero when unknown
}

// estimateWindow estimates a window's use from its last measurement (used % at `at`, resetting
// at `reset`, zero when unknown) plus the cost spent since, times factor. When the window reset
// since the measurement, the new period starts empty at the reset. cost(from) returns the cost
// spent from `from` until now.
func estimateWindow(used float64, hasUsed bool, at, reset time.Time, dur time.Duration, now time.Time, cost func(from time.Time) float64, factor float64) windowEstimate {
	clamp := func(v float64) float64 {
		if v > 100 {
			return 100
		}
		if v < 0 {
			return 0
		}
		return v
	}
	switch {
	case !reset.IsZero() && !now.Before(reset):
		for !now.Before(reset.Add(dur)) {
			reset = reset.Add(dur)
		}
		return windowEstimate{Used: clamp(cost(reset) * factor), ResetAt: reset.Add(dur)}
	case !hasUsed || at.IsZero() || (reset.IsZero() && now.Sub(at) >= dur):
		// Nothing usable to start from: assume the whole window was spent through the proxy.
		return windowEstimate{Used: clamp(cost(now.Add(-dur)) * factor)}
	}
	return windowEstimate{Used: clamp(used + cost(at)*factor), Base: clamp(used), ResetAt: reset}
}

// overCapMargin bounds the safety margin added to an estimate: never stricter than the old fixed 90% cap.
const overCapMargin = 10.0

// overCap reports whether the window should pause the account: the measured part counts as is and
// only the estimated part is inflated by k (capped at overCapMargin points), so a measured 92% is
// not paused by itself and a window estimated from zero still runs up to 90%.
func (w windowEstimate) overCap(k float64) bool {
	return w.Used+math.Min((k-1)*(w.Used-w.Base), overCapMargin) >= 100
}

// usageEstimate is the estimated use of an account's 5h and weekly windows.
type usageEstimate struct {
	Short, Weekly windowEstimate
	From          time.Time // time of the measurement the estimate starts from; zero when none
	Calibrated    bool      // both factors come from this account's own measurements
}

// peak returns the highest estimated use.
func (u usageEstimate) peak() float64 {
	return max(u.Short.Used, u.Weekly.Used)
}

// capFactor is how much the estimated (not measured) part of a window is inflated before it is
// compared with 100%: the estimate is less certain without a calibration.
func (u usageEstimate) capFactor() float64 {
	if u.Calibrated {
		return 1.5
	}
	return 2
}

// overCap reports whether any window is estimated high enough to pause the account.
func (u usageEstimate) overCap() bool {
	k := u.capFactor()
	return u.Short.overCap(k) || u.Weekly.overCap(k)
}

// estimateUsage estimates an account's windows from its anchor and the cost since.
func estimateUsage(anc anchorRec, hasAnchor bool, cal calibration, now time.Time, cost func(from time.Time) float64) usageEstimate {
	sf, wf := cal.factors()
	var u usageEstimate
	u.Calibrated = cal.ShortOK && cal.WeeklyOK
	var at time.Time
	var short, weekly float64
	var shortReset, weeklyReset time.Time
	hasShort, hasWeekly := false, false
	if hasAnchor {
		at = time.Unix(anc.T, 0)
		u.From = at
		if anc.Short != nil {
			short, hasShort = *anc.Short, true
		}
		if anc.Weekly != nil {
			weekly, hasWeekly = *anc.Weekly, true
		}
		if anc.ShortReset > 0 {
			shortReset = time.Unix(anc.ShortReset, 0)
		}
		if anc.WeeklyReset > 0 {
			weeklyReset = time.Unix(anc.WeeklyReset, 0)
		}
	}
	u.Short = estimateWindow(short, hasShort, at, shortReset, shortWindow, now, cost, sf)
	u.Weekly = estimateWindow(weekly, hasWeekly, at, weeklyReset, weeklyWindow, now, cost, wf)
	return u
}
