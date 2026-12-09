package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestSortBySoonestReset(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	infos := map[string]ResetInfo{
		"late":      {ResetAt: now.Add(72 * time.Hour)},
		"soon":      {ResetAt: now.Add(2 * time.Hour)},
		"exhausted": {ResetAt: now.Add(time.Hour), Exhausted: true},
		"stale":     {ResetAt: now.Add(-time.Hour)},
	}
	SetResetInfoProvider(func(id string) (ResetInfo, bool) {
		info, ok := infos[id]
		return info, ok
	})
	t.Cleanup(func() { SetResetInfoProvider(nil) })

	auths := []*Auth{{ID: "exhausted"}, {ID: "late"}, {ID: "unknown"}, {ID: "stale"}, {ID: "soon"}}
	got := SortBySoonestReset(auths, now)
	want := []string{"soon", "late", "unknown", "stale", "exhausted"}
	for i, a := range got {
		if a.ID != want[i] {
			t.Fatalf("position %d: got %s, want %s (full: %v)", i, a.ID, want[i], ids(got))
		}
	}
}

func TestSoonestResetSelectorPick(t *testing.T) {
	now := time.Now()
	SetResetInfoProvider(func(id string) (ResetInfo, bool) {
		switch id {
		case "a":
			return ResetInfo{ResetAt: now.Add(48 * time.Hour)}, true
		case "b":
			return ResetInfo{ResetAt: now.Add(3 * time.Hour)}, true
		}
		return ResetInfo{}, false
	})
	t.Cleanup(func() { SetResetInfoProvider(nil) })

	auths := []*Auth{{ID: "a", Provider: "claude"}, {ID: "b", Provider: "claude"}}
	got, err := (&SoonestResetSelector{}).Pick(context.Background(), "claude", "", cliproxyexecutor.Options{}, auths)
	if err != nil {
		t.Fatalf("Pick: %v", err)
	}
	if got.ID != "b" {
		t.Fatalf("Pick = %s, want b", got.ID)
	}
}

func ids(auths []*Auth) []string {
	out := make([]string, 0, len(auths))
	for _, a := range auths {
		out = append(out, a.ID)
	}
	return out
}

func TestSoonestResetSelectorSkipsOff(t *testing.T) {
	SetResetInfoProvider(nil)
	off := &Auth{ID: "a", Provider: "claude", Metadata: map[string]any{MetadataUsageMode: UsageModeOff}}
	on := &Auth{ID: "b", Provider: "claude"}
	got, err := (&SoonestResetSelector{}).Pick(context.Background(), "claude", "", cliproxyexecutor.Options{}, []*Auth{off, on})
	if err != nil || got.ID != "b" {
		t.Fatalf("Pick = %v, %v; want b", got, err)
	}
	if _, err := (&SoonestResetSelector{}).Pick(context.Background(), "claude", "", cliproxyexecutor.Options{}, []*Auth{off}); err == nil {
		t.Fatal("expected an error when only off credentials are available")
	}
}

func TestSoonestResetSelectorSkipsExhaustedBeforeTier(t *testing.T) {
	SetResetInfoProvider(func(id string) (ResetInfo, bool) {
		if id == "normal" {
			return ResetInfo{Exhausted: true}, true
		}
		return ResetInfo{}, false
	})
	t.Cleanup(func() { SetResetInfoProvider(nil) })
	normal := &Auth{ID: "normal", Provider: "claude"}
	last := &Auth{ID: "last", Provider: "claude", Attributes: map[string]string{"priority": "-10"}}
	got, err := (&SoonestResetSelector{}).Pick(context.Background(), "claude", "", cliproxyexecutor.Options{}, []*Auth{normal, last})
	if err != nil || got.ID != "last" {
		t.Fatalf("Pick = %v, %v; want the healthy last-tier credential", got, err)
	}
	// All exhausted: still a pick.
	SetResetInfoProvider(func(string) (ResetInfo, bool) { return ResetInfo{Exhausted: true}, true })
	if got, err := (&SoonestResetSelector{}).Pick(context.Background(), "claude", "", cliproxyexecutor.Options{}, []*Auth{normal, last}); err != nil || got == nil {
		t.Fatalf("all exhausted: %v, %v; want a pick", got, err)
	}
}

func TestSortBySoonestResetSpendByAndFreeAt(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	infos := map[string]ResetInfo{
		"a": {ResetAt: now.Add(72 * time.Hour), SpendBy: now.Add(6 * time.Hour)},
		"b": {ResetAt: now.Add(24 * time.Hour)},
		"x": {Exhausted: true, FreeAt: now.Add(5 * time.Hour)},
		"y": {Exhausted: true, FreeAt: now.Add(2 * time.Hour)},
		"z": {Exhausted: true},
	}
	SetResetInfoProvider(func(id string) (ResetInfo, bool) { i, ok := infos[id]; return i, ok })
	t.Cleanup(func() { SetResetInfoProvider(nil) })
	got := ids(SortBySoonestReset([]*Auth{{ID: "z"}, {ID: "x"}, {ID: "b"}, {ID: "y"}, {ID: "a"}}, now))
	if want := "[a b y x z]"; fmtIDs(got) != want {
		t.Fatalf("got %v, want %s", got, want)
	}
	infos["a"] = ResetInfo{ResetAt: now.Add(72 * time.Hour), SpendBy: now.Add(72 * time.Hour)}
	got = ids(SortBySoonestReset([]*Auth{{ID: "a"}, {ID: "b"}}, now))
	if got[0] != "b" {
		t.Fatalf("late credit: got %v, want b first", got)
	}
}

func fmtIDs(s []string) string { return "[" + strings.Join(s, " ") + "]" }
