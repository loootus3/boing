package subsusage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// Not *.json: the auth watcher treats every JSON file in the auth dir as a credential.
	opencodeHistoryFileName = "opencode-usage-history.dat"
	opencodePollPeriod      = 3 * time.Minute
	opencodeFirstPoll       = 5 * time.Second
	opencodePollTimeout     = 20 * time.Second
	opencodeKeepDuration    = 14 * 24 * time.Hour
)

// opencodeUsageURL is a variable so tests can point it at a local server.
var opencodeUsageURL = "https://opencode.ai/inference/go/v1/usage"

// OpenCodeKey is one configured OpenCode Go account. Key is never serialised.
type OpenCodeKey struct {
	Name     string
	Priority int
	Key      string
}

// OpenCodeWindow is one usage window; Percent is the share already used (0-100).
type OpenCodeWindow struct {
	Status   string `json:"status"`
	Percent  int    `json:"percent"`
	ResetsAt string `json:"resetsAt"`
}

type opencodeSnapshot struct {
	Rolling OpenCodeWindow
	Weekly  OpenCodeWindow
	Monthly OpenCodeWindow
	Updated time.Time
	Err     string
	Fails   int
}

// OpenCodeTracker polls OpenCode Go usage for every configured key.
type OpenCodeTracker struct {
	mu      sync.Mutex
	snaps   map[string]*opencodeSnapshot
	history map[string][][4]int64
	path    string
	loaded  bool
	once    sync.Once
	client  *http.Client
}

var defaultOpenCode = &OpenCodeTracker{
	snaps:   map[string]*opencodeSnapshot{},
	history: map[string][][4]int64{},
	client:  &http.Client{Timeout: opencodePollTimeout},
}

// DefaultOpenCode returns the process-wide OpenCode Go tracker.
func DefaultOpenCode() *OpenCodeTracker { return defaultOpenCode }

// Start begins polling keys() in the background; later calls are ignored.
func (o *OpenCodeTracker) Start(keys func() []OpenCodeKey) {
	if keys == nil {
		return
	}
	o.once.Do(func() {
		go func() {
			time.Sleep(opencodeFirstPoll)
			for {
				o.Poll(context.Background(), keys())
				time.Sleep(opencodePollPeriod)
			}
		}()
	})
}

// parseOpenCodeUsage decodes the usage response body.
func parseOpenCodeUsage(raw []byte) (rolling, weekly, monthly OpenCodeWindow, err error) {
	var body struct {
		Usage struct {
			Rolling OpenCodeWindow `json:"rolling"`
			Weekly  OpenCodeWindow `json:"weekly"`
			Monthly OpenCodeWindow `json:"monthly"`
		} `json:"usage"`
	}
	if err = json.Unmarshal(raw, &body); err != nil {
		return rolling, weekly, monthly, errors.New("resposta inválida")
	}
	return body.Usage.Rolling, body.Usage.Weekly, body.Usage.Monthly, nil
}

// fetch queries one key. Errors never contain the key.
func (o *OpenCodeTracker) fetch(ctx context.Context, key string) (r, w, m OpenCodeWindow, err error) {
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, opencodeUsageURL, nil)
	if errReq != nil {
		return r, w, m, errors.New("requisição inválida")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", "cli-proxy-api-usage/1.0")
	req.Header.Set("Accept", "application/json")
	resp, errDo := o.client.Do(req)
	if errDo != nil {
		// url.Error may echo the URL but never headers; keep only a short generic text.
		if ctx.Err() != nil || strings.Contains(errDo.Error(), "Timeout") {
			return r, w, m, errors.New("tempo esgotado")
		}
		return r, w, m, errors.New("falha de rede")
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return r, w, m, errors.New("chave inválida")
	case http.StatusForbidden:
		return r, w, m, errors.New("sem plano Go")
	default:
		return r, w, m, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	buf := make([]byte, 0, 2048)
	tmp := make([]byte, 2048)
	for len(buf) < 1<<20 {
		n, errRead := resp.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if errRead != nil {
			break
		}
	}
	return parseOpenCodeUsage(buf)
}

// Poll queries every key once, updates the snapshots and history, and saves the history.
func (o *OpenCodeTracker) Poll(ctx context.Context, keys []OpenCodeKey) {
	o.ensureLoaded()
	now := time.Now()
	for _, k := range keys {
		r, w, m, err := o.fetch(ctx, k.Key)
		o.record(k.Name, r, w, m, err, now)
	}
	o.save(now)
}

func (o *OpenCodeTracker) record(name string, r, w, m OpenCodeWindow, err error, now time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.snaps[name]
	if s == nil {
		s = &opencodeSnapshot{}
		o.snaps[name] = s
	}
	if err != nil {
		s.Err = err.Error()
		s.Fails++
		return
	}
	s.Rolling, s.Weekly, s.Monthly = r, w, m
	s.Updated, s.Err, s.Fails = now, "", 0
	o.history[name] = append(o.history[name], [4]int64{now.Unix(), int64(r.Percent), int64(w.Percent), int64(m.Percent)})
	pruneOpenCodeHistory(o.history, now)
}

// pruneOpenCodeHistory drops samples older than the keep window and empty accounts.
func pruneOpenCodeHistory(h map[string][][4]int64, now time.Time) {
	min := now.Add(-opencodeKeepDuration).Unix()
	for name, pts := range h {
		i := sort.Search(len(pts), func(i int) bool { return pts[i][0] >= min })
		if i >= len(pts) {
			delete(h, name)
		} else if i > 0 {
			h[name] = append([][4]int64(nil), pts[i:]...)
		}
	}
}

// ensureLoaded reads the history file once, using the directory the Claude history was started with.
func (o *OpenCodeTracker) ensureLoaded() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.loaded {
		return
	}
	o.loaded = true
	h := DefaultHistory()
	h.mu.Lock()
	p := h.path
	h.mu.Unlock()
	if p == "" {
		return
	}
	o.path = filepath.Join(filepath.Dir(p), opencodeHistoryFileName)
	raw, err := os.ReadFile(o.path)
	if err != nil {
		return
	}
	var loaded map[string][][4]int64
	if json.Unmarshal(raw, &loaded) != nil {
		log.Warnf("subsusage: ignoring unreadable %s", o.path)
		return
	}
	for name, pts := range loaded {
		o.history[name] = append(pts, o.history[name]...)
	}
}

func (o *OpenCodeTracker) save(now time.Time) {
	o.mu.Lock()
	pruneOpenCodeHistory(o.history, now)
	path := o.path
	raw, err := json.Marshal(o.history)
	o.mu.Unlock()
	if path == "" || err != nil {
		return
	}
	tmp := path + ".tmp"
	if err = os.WriteFile(tmp, raw, 0o600); err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		log.Warnf("subsusage: save opencode history: %v", err)
	}
}

type opencodeAccountJSON struct {
	ID       string         `json:"id"`
	Label    string         `json:"label"`
	Priority int            `json:"priority"`
	Rolling  OpenCodeWindow `json:"rolling"`
	Weekly   OpenCodeWindow `json:"weekly"`
	Monthly  OpenCodeWindow `json:"monthly"`
	Updated  string         `json:"updated"`
	Stale    bool           `json:"stale"`
	Error    string         `json:"error"`
}

// Response builds the /usage/api/opencode payload for the given (already sorted) keys. It carries no key material.
func (o *OpenCodeTracker) Response(keys []OpenCodeKey, now time.Time) map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	accounts := make([]opencodeAccountJSON, 0, len(keys))
	hist := map[string][][4]int64{}
	for i, k := range keys {
		a := opencodeAccountJSON{ID: k.Name, Label: fmt.Sprintf("Conta %d", i+1), Priority: k.Priority}
		if s := o.snaps[k.Name]; s != nil {
			a.Rolling, a.Weekly, a.Monthly, a.Error = s.Rolling, s.Weekly, s.Monthly, s.Err
			if !s.Updated.IsZero() {
				a.Updated = s.Updated.UTC().Format(time.RFC3339)
				a.Stale = s.Fails > 0
			}
		}
		accounts = append(accounts, a)
		pts := o.history[k.Name]
		if pts == nil {
			pts = [][4]int64{}
		}
		hist[k.Name] = pts
	}
	return map[string]any{
		"configured": len(keys) > 0,
		"accounts":   accounts,
		"history":    hist,
		"now":        now.UTC().Format(time.RFC3339),
	}
}
