package subsusage

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

//go:embed accounts.html
var accountsPage []byte

var accountsETag = func() string { sum := sha256.Sum256(accountsPage); return `"` + hex.EncodeToString(sum[:12]) + `"` }()

// renewWait is how long verify waits for the credential written by a login to be loaded.
const renewWait = 12 * time.Second

// registerAccounts adds the /accounts page and its API. Everything sits behind lanOnly like /usage;
// state-changing calls also need the page header (requireUIHeader).
func registerAccounts(engine *gin.Engine, g *gin.RouterGroup, t *Tracker, h Handlers) {
	page := func(c *gin.Context) {
		c.Header("Cache-Control", "no-cache")
		c.Header("ETag", accountsETag)
		if strings.Contains(c.GetHeader("If-None-Match"), accountsETag) {
			c.Status(http.StatusNotModified)
			return
		}
		c.Data(http.StatusOK, "text/html; charset=utf-8", accountsPage)
	}
	ag := engine.Group("/accounts", lanOnly())
	ag.GET("", page)
	ag.GET("/", page)

	g.GET("/api/accounts", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"now": time.Now().UTC(), "accounts": t.Accounts()})
	})

	// {"auth_id", "since": unix ms} runs after a browser login: it checks the account's
	// credential was rewritten since the login started, clears its cooldown and error state, and
	// makes one minimal test call through it.
	g.POST("/api/accounts/verify", requireUIHeader(func(c *gin.Context) {
		body, ok := readBody(c)
		if !ok {
			return
		}
		authID := strings.TrimSpace(ojson.GetBytes(body, "auth_id").String())
		sinceMs := ojson.GetBytes(body, "since").Int()
		if authID == "" || sinceMs <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "auth_id e since são obrigatórios"})
			return
		}
		// Prefer the server's own record of when the login started: the browser clock may be off.
		since := time.UnixMilli(sinceMs).Add(-5 * time.Second)
		if started := t.LoginStartedAt(); !started.IsZero() && time.Since(started) < 15*time.Minute {
			since = started.Add(-2 * time.Second)
		}
		deadline := time.Now().Add(renewWait)
		var renewed map[string]string
		for {
			renewed = t.RenewedSince(since)
			if _, ok := renewed[authID]; ok || time.Now().After(deadline) {
				break
			}
			select {
			case <-c.Request.Context().Done():
				return
			case <-time.After(time.Second):
			}
		}
		if _, ok := renewed[authID]; !ok {
			var others []string
			for _, email := range renewed {
				others = append(others, email)
			}
			sort.Strings(others)
			c.JSON(http.StatusOK, gin.H{"renewed": false, "other_accounts": others})
			return
		}
		if err := t.AfterRenew(c.Request.Context(), authID); err != nil {
			log.Warnf("subsusage: clear state of %s after renewal: %v", authID, err)
		}
		res, err := t.TestCall(c.Request.Context(), authID)
		if err != nil {
			c.JSON(http.StatusOK, gin.H{"renewed": true, "error": err.Error()})
			return
		}
		log.Infof("subsusage: test call after renewal of %s: ok=%v model=%s %dms", authID, res.OK, res.Model, res.Millis)
		c.JSON(http.StatusOK, gin.H{"renewed": true, "test": res})
	}))

	// {"auth_id", "confirm": "<e-mail of the account>"} takes the account out of the rotation and
	// deletes its credential file. The page asks for explicit confirmation first.
	if h.DeleteFile != nil {
		g.POST("/api/accounts/remove", requireUIHeader(func(c *gin.Context) {
			// The delete handler reads the query string: refuse any the caller sent (e.g. all=true).
			if c.Request.URL.RawQuery != "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "parâmetros inesperados"})
				return
			}
			body, ok := readBody(c)
			if !ok {
				return
			}
			authID := strings.TrimSpace(ojson.GetBytes(body, "auth_id").String())
			confirm := strings.TrimSpace(ojson.GetBytes(body, "confirm").String())
			a := t.authByID(authID)
			if !isClaudeOAuth(a) {
				c.JSON(http.StatusNotFound, gin.H{"error": "conta não encontrada"})
				return
			}
			want := oauthEmail(a)
			if want == "" {
				want = a.ID
			}
			if confirm == "" || !strings.EqualFold(confirm, want) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "confirmação não confere com a conta"})
				return
			}
			name := filepath.Base(a.FileSnapshotPath())
			if name == "" || name == "." || name == string(filepath.Separator) {
				name = a.ID
			}
			c.Request.URL.RawQuery = url.Values{"name": {name}}.Encode()
			setBody(c, nil)
			log.Infof("subsusage: removing account %s (confirmed on /accounts)", want)
			h.DeleteFile(c)
		}))
	}
}

// authByID returns the credential with the given ID, or nil.
func (t *Tracker) authByID(authID string) *coreauth.Auth {
	t.mu.RLock()
	manager := t.manager
	t.mu.RUnlock()
	if manager == nil || authID == "" {
		return nil
	}
	for _, a := range manager.List() {
		if a != nil && a.ID == authID {
			return a
		}
	}
	return nil
}
