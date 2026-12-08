package auth

import (
	"context"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestSoonestResetSkipsPausedUnlessAllPaused(t *testing.T) {
	paused := map[string]bool{"a": true}
	SetResetInfoProvider(func(id string) (ResetInfo, bool) { return ResetInfo{Paused: paused[id]}, true })
	defer SetResetInfoProvider(nil)
	auths := []*Auth{{ID: "a", Provider: "claude"}, {ID: "b", Provider: "claude"}}
	s := &SoonestResetSelector{}
	got, err := s.Pick(context.Background(), "claude", "claude-opus-5-5", cliproxyexecutor.Options{}, auths)
	if err != nil || got.ID != "b" {
		t.Fatalf("pick with a paused: %v %v, want b", got, err)
	}
	paused["b"] = true
	got, err = s.Pick(context.Background(), "claude", "claude-opus-5-5", cliproxyexecutor.Options{}, auths)
	if err != nil || got == nil {
		t.Fatalf("all paused: %v %v, want a pick instead of a certain 503", got, err)
	}
}
