package subsusage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const opencodeSample = `{"usage":{"rolling":{"status":"rate-limited","percent":100,"resetsAt":"2026-12-15T09:15:14.000Z"},"weekly":{"status":"ok","percent":42,"resetsAt":"2026-12-20T00:00:00.000Z"},"monthly":{"status":"ok","percent":21,"resetsAt":"2027-01-01T00:00:00.000Z"}}}`

func newTestOpenCode() *OpenCodeTracker {
	return &OpenCodeTracker{snaps: map[string]*opencodeSnapshot{}, history: map[string][][4]int64{}, loaded: true, client: &http.Client{Timeout: time.Second}}
}

func TestParseOpenCodeUsage(t *testing.T) {
	r, w, m, err := parseOpenCodeUsage([]byte(opencodeSample))
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "rate-limited" || r.Percent != 100 || r.ResetsAt != "2026-12-15T09:15:14.000Z" {
		t.Fatalf("rolling = %+v", r)
	}
	if w.Percent != 42 || m.Percent != 21 || w.Status != "ok" {
		t.Fatalf("weekly=%+v monthly=%+v", w, m)
	}
	if _, _, _, err = parseOpenCodeUsage([]byte("nope")); err == nil {
		t.Fatal("expected error for invalid body")
	}
}

func TestOpenCodeFetchErrors(t *testing.T) {
	const key = "sk-secret-key-123"
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Errorf("missing bearer header")
		}
		w.WriteHeader(code)
		if code == http.StatusOK {
			_, _ = w.Write([]byte(opencodeSample))
		}
	}))
	defer srv.Close()
	old := opencodeUsageURL
	opencodeUsageURL = srv.URL
	defer func() { opencodeUsageURL = old }()
	o := newTestOpenCode()
	for c, want := range map[int]string{401: "chave inválida", 403: "sem plano Go", 500: "HTTP 500"} {
		code = c
		_, _, _, err := o.fetch(context.Background(), key)
		if err == nil || err.Error() != want {
			t.Fatalf("code %d: err = %v, want %q", c, err, want)
		}
	}
	code = 200
	r, _, _, err := o.fetch(context.Background(), key)
	if err != nil || r.Percent != 100 {
		t.Fatalf("ok fetch: %+v %v", r, err)
	}
}

func TestOpenCodeResponseHasNoKey(t *testing.T) {
	const key = "sk-secret-key-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(opencodeSample))
	}))
	defer srv.Close()
	old := opencodeUsageURL
	opencodeUsageURL = srv.URL
	defer func() { opencodeUsageURL = old }()
	o := newTestOpenCode()
	keys := []OpenCodeKey{{Name: "opencode-go-1", Priority: 1, Key: key}}
	o.Poll(context.Background(), keys)
	raw, err := json.Marshal(o.Response(keys, time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), key) || strings.Contains(string(raw), "secret") {
		t.Fatalf("response leaks key: %s", raw)
	}
	if !strings.Contains(string(raw), `"label":"Conta 1"`) || !strings.Contains(string(raw), `"configured":true`) {
		t.Fatalf("unexpected response: %s", raw)
	}
	if len(o.history["opencode-go-1"]) != 1 {
		t.Fatalf("history = %v", o.history)
	}
}

func TestOpenCodeStaleKeepsSnapshot(t *testing.T) {
	o := newTestOpenCode()
	now := time.Now()
	o.record("a", OpenCodeWindow{Percent: 10}, OpenCodeWindow{}, OpenCodeWindow{}, nil, now)
	o.record("a", OpenCodeWindow{}, OpenCodeWindow{}, OpenCodeWindow{}, context.DeadlineExceeded, now)
	resp := o.Response([]OpenCodeKey{{Name: "a"}}, now)
	acc := resp["accounts"].([]opencodeAccountJSON)[0]
	if !acc.Stale || acc.Rolling.Percent != 10 || acc.Error == "" {
		t.Fatalf("acc = %+v", acc)
	}
}

func TestPruneOpenCodeHistory(t *testing.T) {
	now := time.Now()
	old := now.Add(-15 * 24 * time.Hour).Unix()
	fresh := now.Add(-time.Hour).Unix()
	h := map[string][][4]int64{
		"a": {{old, 1, 2, 3}, {fresh, 4, 5, 6}},
		"b": {{old, 1, 2, 3}},
	}
	pruneOpenCodeHistory(h, now)
	if len(h["a"]) != 1 || h["a"][0][0] != fresh {
		t.Fatalf("a = %v", h["a"])
	}
	if _, ok := h["b"]; ok {
		t.Fatal("b should be dropped")
	}
}
