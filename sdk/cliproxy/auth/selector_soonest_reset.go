package auth

import (
	"context"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// ResetInfo describes the subscription window state of one credential as observed by an
// external usage tracker (for example the local /usage dashboard poller).
type ResetInfo struct {
	// ResetAt is when the credential's long (weekly) subscription window resets.
	ResetAt time.Time
	// Exhausted reports that at least one window is fully used (>= 100%).
	Exhausted bool
	// FableExhausted reports that the credential's own weekly Fable allowance is fully used, so
	// Fable requests would be refused while other models still work.
	FableExhausted bool
	// Paused reports that the tracker took the credential out of the rotation: its usage can
	// only be estimated and the estimate reached the safety cap.
	Paused bool
	// SpendBy is the deadline for spending the credential's quota: its weekly reset, or earlier
	// when a weekly/full reset credit expires first. Zero means ResetAt.
	SpendBy time.Time
	// FreeAt is when the last window at 100% resets, i.e. when an exhausted credential is
	// usable again. Zero when unknown.
	FreeAt time.Time
}

// isFableModel reports whether a model draws on the Fable-scoped weekly allowance.
func isFableModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "fable")
}

// withoutFableExhausted drops the credentials whose Fable allowance is used up.
func withoutFableExhausted(auths []*Auth) []*Auth {
	out := make([]*Auth, 0, len(auths))
	for _, a := range auths {
		if info, ok := lookupResetInfo(a.ID); ok && info.FableExhausted {
			continue
		}
		out = append(out, a)
	}
	return out
}

// withoutPaused drops the credentials the usage tracker paused.
func withoutPaused(auths []*Auth) []*Auth {
	out := make([]*Auth, 0, len(auths))
	for _, a := range auths {
		if info, ok := lookupResetInfo(a.ID); ok && info.Paused {
			continue
		}
		out = append(out, a)
	}
	return out
}

// withoutExhausted drops the credentials with a fully used window.
func withoutExhausted(auths []*Auth) []*Auth {
	out := make([]*Auth, 0, len(auths))
	for _, a := range auths {
		if info, ok := lookupResetInfo(a.ID); ok && info.Exhausted {
			continue
		}
		out = append(out, a)
	}
	return out
}

// ResetInfoFunc returns the latest known ResetInfo for an auth ID.
type ResetInfoFunc func(authID string) (ResetInfo, bool)

var resetInfoProvider atomic.Pointer[ResetInfoFunc]

// SetResetInfoProvider installs the source of reset information used by SoonestResetSelector.
// Passing nil removes it, making the selector behave like fill-first.
func SetResetInfoProvider(fn ResetInfoFunc) {
	if fn == nil {
		resetInfoProvider.Store(nil)
		return
	}
	resetInfoProvider.Store(&fn)
}

func lookupResetInfo(authID string) (ResetInfo, bool) {
	fn := resetInfoProvider.Load()
	if fn == nil || *fn == nil {
		return ResetInfo{}, false
	}
	return (*fn)(authID)
}

// MetadataUsageMode is the auth-file field holding a credential's spending mode:
// "normal" (default), "last" (only when nothing else is available) or "off" (never spent).
// "last" and "off" are also expressed through the credential priority so that every
// strategy keeps them behind normal credentials; "off" is additionally filtered here.
const MetadataUsageMode = "usage_mode"

// Usage modes stored in MetadataUsageMode.
const (
	UsageModeNormal = "normal"
	UsageModeLast   = "last"
	UsageModeOff    = "off"
)

// AuthUsageMode returns the credential's usage mode, defaulting to normal.
func AuthUsageMode(a *Auth) string {
	if a == nil || a.Metadata == nil {
		return UsageModeNormal
	}
	if v, ok := a.Metadata[MetadataUsageMode].(string); ok {
		switch v {
		case UsageModeLast, UsageModeOff:
			return v
		}
	}
	return UsageModeNormal
}

// AuthAccessToken returns the bearer access token stored on an OAuth credential.
func AuthAccessToken(a *Auth) string {
	return authAccessToken(a)
}

// SoonestResetSelector spends the credential whose subscription window resets first, so
// quota that is about to expire is used before quota that would carry on for longer.
// Exhausted credentials go last, and credentials without known reset data sit in between.
// Priority tiers and cooldowns are honoured exactly like FillFirstSelector.
type SoonestResetSelector struct{}

// Pick selects the available auth with the nearest subscription reset.
func (s *SoonestResetSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	_ = opts
	now := time.Now()
	// Every tier is kept here: a model order may start in a lower tier, and the highest tier is
	// applied below for everything else.
	available, err := getSelectorAvailableAuthsAcrossPriorities(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	usable := available[:0:0]
	for _, a := range available {
		if AuthUsageMode(a) != UsageModeOff {
			usable = append(usable, a)
		}
	}
	if len(usable) == 0 {
		return nil, &Error{Code: "auth_unavailable", Message: "all available credentials are set to not be used", HTTPStatus: 503}
	}
	// A paused credential (estimated usage at the cap) is skipped while another one is available;
	// when every candidate is paused they are still tried, since refusing would be a certain 503.
	if rest := withoutPaused(usable); len(rest) > 0 {
		usable = rest
	}
	// Exhausted credentials are dropped before the priority tier is chosen, like paused ones:
	// otherwise an exhausted normal-tier credential would beat a healthy "last" one. When all are
	// exhausted they are still tried (see SortBySoonestReset).
	if rest := withoutExhausted(usable); len(rest) > 0 {
		usable = rest
	}
	// Fable has its own weekly allowance: a credential that used all of it would only answer 429,
	// so it is skipped for Fable while another one still has room.
	if isFableModel(model) {
		if rest := withoutFableExhausted(usable); len(rest) > 0 {
			usable = rest
		}
	}
	// A model with its own credential order (prefer_models / prefer_rank) is served by the
	// first available credential of that order, from any priority tier.
	if ranked := preferModelAuths(usable, model); len(ranked) > 0 {
		return sortByPreferRank(ranked, now)[0], nil
	}
	// The candidates span every tier when some credential has a model order (see
	// availableAuthsForSelector); everything else keeps the highest available tier.
	usable = highestPriorityAuths(usable)
	usable = preferCodexWebsocketAuths(ctx, provider, usable)
	ordered := SortBySoonestReset(usable, now)
	return ordered[0], nil
}

// SortBySoonestReset returns a copy of auths ordered by spending preference.
func SortBySoonestReset(auths []*Auth, now time.Time) []*Auth {
	type ranked struct {
		auth    *Auth
		class   int
		resetAt time.Time
		freeAt  time.Time
	}
	items := make([]ranked, 0, len(auths))
	for _, a := range auths {
		if a == nil {
			continue
		}
		item := ranked{auth: a, class: 1}
		if info, ok := lookupResetInfo(a.ID); ok {
			switch {
			case info.Exhausted:
				item.class = 2
				item.freeAt = info.FreeAt
			case !info.ResetAt.IsZero() && info.ResetAt.After(now):
				item.class = 0
				item.resetAt = info.ResetAt
				// An expiring reset credit makes an earlier deadline for spending the quota.
				if info.SpendBy.After(now) && info.SpendBy.Before(info.ResetAt) {
					item.resetAt = info.SpendBy
				}
			}
		}
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].class != items[j].class {
			return items[i].class < items[j].class
		}
		if items[i].class == 0 && !items[i].resetAt.Equal(items[j].resetAt) {
			return items[i].resetAt.Before(items[j].resetAt)
		}
		// Exhausted credentials: the one that comes back first goes first, unknown last.
		if items[i].class == 2 && !items[i].freeAt.Equal(items[j].freeAt) {
			if items[i].freeAt.IsZero() || items[j].freeAt.IsZero() {
				return !items[i].freeAt.IsZero()
			}
			return items[i].freeAt.Before(items[j].freeAt)
		}
		return false
	})
	out := make([]*Auth, 0, len(items))
	for _, it := range items {
		out = append(out, it.auth)
	}
	return out
}
