package remote

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEncryptedDashboard(t *testing.T) {
	t.Setenv("UPSTASH_REDIS_REST_URL", "https://example.invalid")
	t.Setenv("UPSTASH_REDIS_REST_TOKEN", "test")
	t.Setenv("DASHBOARD_ENCRYPTION_KEY", strings.Repeat("ab", 32))
	s, err := NewStore()
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var args []string
		if r.Header.Get("Authorization") != "Bearer test" || json.NewDecoder(r.Body).Decode(&args) != nil {
			http.Error(w, "unauthorized", 401)
			return
		}
		var result any
		switch args[0] {
		case "GET":
			if stored != "" {
				result = stored
			}
		case "EVAL":
			result = 0
			if stored == args[4] {
				stored = args[5]
				result = 1
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"result": result})
	}))
	defer server.Close()
	s.url = server.URL
	ctx := t.Context()
	v, data, err := s.Load(ctx)
	if err != nil || v != "" || data != nil {
		t.Fatal("expected empty record")
	}
	if err = s.Save(ctx, v, []byte("private")); err != nil {
		t.Fatal(err)
	}
	if err = s.Save(ctx, v, []byte("stale")); err != ErrConflict {
		t.Fatal("missed conflict")
	}
	v, data, err = s.Load(ctx)
	if err != nil || string(data) != "private" || strings.Contains(v, "private") {
		t.Fatal("encrypted roundtrip failed")
	}
	s2, _ := NewStore()
	s2.url = server.URL
	if err = s2.Save(ctx, v, []byte("updated")); err != nil {
		t.Fatal(err)
	}
	_, data, err = s.Load(ctx)
	if err != nil || string(data) != "updated" {
		t.Fatal("missing update")
	}
}
