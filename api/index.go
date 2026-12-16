package handler

import (
	"bytes"
	"claude2api/config"
	"claude2api/core"
	"claude2api/remote"
	"claude2api/router"
	"crypto/subtle"
	"github.com/gin-gonic/gin"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

var app http.Handler
var initial []byte
var edits sync.Mutex

func init() {
	config.RemoteDashboard = true
	cfg := config.ConfigInstance
	cfg.EnableGateway = false
	cfg.EnableMirrorApi = false
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	initial, _ = cfg.DashboardJSON()
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.CustomRecoveryWithWriter(nil, func(c *gin.Context, _ any) { c.AbortWithStatus(500) }))
	router.SetupRoutes(r)
	app = r
}

func Handler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	path := r.URL.Path
	if path == "/" {
		http.Redirect(w, r, "/keys", 302)
		return
	}
	if path == "/keys" || path == "/health" || r.Method == "OPTIONS" {
		app.ServeHTTP(w, r)
		return
	}
	cfg := config.ConfigInstance
	if cfg.APIKey == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+cfg.APIKey)) != 1 {
		http.Error(w, "Unauthorized", 401)
		return
	}
	store, err := remote.NewStore()
	if err != nil {
		http.Error(w, "Redis configuration missing", 503)
		return
	}
	serve(w, r, store)
}

func serve(w http.ResponseWriter, r *http.Request, store *remote.Store) {
	// Serialize dashboard updates inside this instance, without holding the
	// lock for long-running chat or event streams.
	edits.Lock()
	locked := true
	defer func() {
		if locked {
			edits.Unlock()
		}
	}()
	version, data, err := store.Load(r.Context())
	if err != nil {
		http.Error(w, "Cannot read dashboard", 503)
		return
	}
	if data == nil {
		data = initial
	}
	cfg := config.ConfigInstance
	before, _ := cfg.DashboardJSON()
	if !bytes.Equal(before, data) && cfg.RestoreDashboard(data) != nil {
		http.Error(w, "Invalid dashboard", 503)
		return
	}
	if r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/keys/api/") {
		if r.URL.Path == "/keys/api/backup" {
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, r)
			if rec.Code >= 400 {
				http.Error(w, rec.Body.String(), rec.Code)
				return
			}
			after, err := cfg.DashboardJSON()
			if err == nil && !bytes.Equal(data, after) {
				err = store.Save(r.Context(), version, after)
			}
			if err != nil {
				_ = cfg.RestoreDashboard(data)
				http.Error(w, "Cannot save dashboard", 503)
				return
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		after, err := cfg.DashboardJSON()
		if err == nil && rec.Code < 400 && !bytes.Equal(data, after) {
			err = store.Save(r.Context(), version, after)
		}
		if err != nil || rec.Code >= 400 {
			_ = cfg.RestoreDashboard(data)
		}
		if err == remote.ErrConflict {
			http.Error(w, err.Error(), 409)
			return
		}
		if err != nil {
			http.Error(w, "Cannot save dashboard", 503)
			return
		}
		for key, values := range rec.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}
	if r.Method == "GET" && r.URL.Path == "/keys/api/backup" {
		app.ServeHTTP(w, r)
		return
	}
	edits.Unlock()
	locked = false
	if strings.HasSuffix(r.URL.Path, "/v1/models") {
		cfg.RwMutx.RLock()
		sessions := append([]config.SessionInfo(nil), cfg.Sessions...)
		cfg.RwMutx.RUnlock()
		for _, s := range sessions {
			if !s.Disabled && core.FetchBootstrapModels(s.SessionKey, s.ExtraCookie, s.DeviceID) != nil {
				break
			}
		}
	}
	app.ServeHTTP(w, r)
}
