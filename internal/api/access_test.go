package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gamarr/internal/config"
)

const testPassword = "secret123"

// addUser creates an account directly and returns its ID and a session.
func (e *testEnv) addUser(name, role string) (int64, string) {
	e.t.Helper()
	hash, err := hashPassword(testPassword)
	if err != nil {
		e.t.Fatal(err)
	}
	id, err := e.jobs.CreateUser(name, hash, role)
	if err != nil {
		e.t.Fatal(err)
	}
	return id, e.signIn(name, testPassword)
}

func (e *testEnv) signIn(name, password string) string {
	e.t.Helper()
	rr := e.do("POST", "/api/login", fmt.Sprintf(`{"username":%q,"password":%q}`, name, password))
	wantStatus(e.t, rr, 200)
	token, _ := decodeMap(e.t, rr)["token"].(string)
	if token == "" {
		e.t.Fatalf("no token for %s", name)
	}
	return token
}

func TestServerPathsAndWebhooksAreAdminOnly(t *testing.T) {
	roms := filepath.Join(t.TempDir(), "roms")
	env := newTestEnv(t, func(cfg *config.Config) { cfg.GamesRomsPath = roms })
	_, admin := env.addUser("root", "admin")
	_, user := env.addUser("bob", "user")

	src := filepath.Join(t.TempDir(), "game.nes")
	if err := os.WriteFile(src, []byte("rom"), 0644); err != nil {
		t.Fatal(err)
	}
	importBody, _ := json.Marshal(map[string]any{"files": []map[string]any{{"path": src, "platform": "NES", "platform_slug": "nes"}}})
	scanBody, _ := json.Marshal(map[string]string{"directory": filepath.Dir(src)})

	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/api/import/files", string(importBody)},
		{"POST", "/api/import/scan", string(scanBody)},
		{"GET", "/api/webhooks", ""},
		{"POST", "/api/webhooks", `{"name":"n","url":"http://hooks.test/x"}`},
		{"POST", "/api/webhooks/test", `{}`},
		{"DELETE", "/api/webhooks/1", ""},
	} {
		if rr := env.do(tc.method, tc.path, tc.body, withSession(user)); rr.Code != http.StatusForbidden {
			t.Errorf("%s %s as a user = %d, want 403", tc.method, tc.path, rr.Code)
		}
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("a refused import moved the file: %v", err)
	}

	wantStatus(t, env.do("POST", "/api/import/scan", string(scanBody), withSession(admin)), 200)
	rr := env.do("POST", "/api/import/files", string(importBody), withSession(admin))
	wantStatus(t, rr, 200)
	if _, err := os.Stat(filepath.Join(roms, "nes", "game.nes")); err != nil {
		t.Errorf("admin import did not land in the library: %v (%s)", err, rr.Body.String())
	}
}

func TestImportFilesRejectsPlatformOutsideLibrary(t *testing.T) {
	root := t.TempDir()
	env := newTestEnv(t, func(cfg *config.Config) { cfg.GamesRomsPath = filepath.Join(root, "roms") })
	src := filepath.Join(t.TempDir(), "game.nes")
	if err := os.WriteFile(src, []byte("rom"), 0644); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"files": []map[string]any{{"path": src, "platform_slug": "../escaped"}}})
	rr := env.do("POST", "/api/import/files", string(body))
	wantStatus(t, rr, 200)
	if m := decodeMap(t, rr); m["imported"] != float64(0) {
		t.Errorf("imported = %v, want 0", m["imported"])
	}
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source was moved: %v", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Errorf("created %v", entries)
	}
}

func TestSessionsRevoked(t *testing.T) {
	for _, tc := range []struct {
		name, method, body string
		want               int
	}{
		{"deleted", "DELETE", "", 401},
		{"demoted", "PATCH", `{"role":"user"}`, 401},
		{"password reset", "PATCH", `{"password":"another-secret"}`, 401},
		{"role unchanged", "PATCH", `{"role":"admin"}`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, nil)
			_, admin := env.addUser("root", "admin")
			id, target := env.addUser("bob", "admin")
			wantStatus(t, env.do("GET", "/api/settings", "", withSession(target)), 200)
			wantStatus(t, env.do(tc.method, fmt.Sprintf("/api/users/%d", id), tc.body, withSession(admin)), 200)
			wantStatus(t, env.do("GET", "/api/settings", "", withSession(target)), tc.want)
			wantStatus(t, env.do("GET", "/api/settings", "", withSession(admin)), 200)
		})
	}

	t.Run("resetting your own password keeps this session only", func(t *testing.T) {
		env := newTestEnv(t, nil)
		id, here := env.addUser("root", "admin")
		elsewhere := env.signIn("root", testPassword)
		wantStatus(t, env.do("PATCH", fmt.Sprintf("/api/users/%d", id), `{"password":"another-secret"}`, withSession(here)), 200)
		wantStatus(t, env.do("GET", "/api/settings", "", withSession(here)), 200)
		wantStatus(t, env.do("GET", "/api/settings", "", withSession(elsewhere)), 401)
	})

	t.Run("AUTH_USERNAME session ends when the first account replaces it", func(t *testing.T) {
		env := newTestEnv(t, func(cfg *config.Config) { cfg.AuthUsername, cfg.AuthPassword = "owner", "owner-password" })
		legacy := env.signIn("owner", "owner-password")
		wantStatus(t, env.do("POST", "/api/register", `{"username":"root","password":"secret123"}`, withSession(legacy)), 201)
		wantStatus(t, env.do("GET", "/api/settings", "", withSession(legacy)), 401)
	})
}

func TestLoginRateLimit(t *testing.T) {
	const limit = 20 // the "login" rule in NewRouter
	blocked := func(proxies []string, opts func(i int) reqOpt) (n int) {
		env := newTestEnv(t, func(cfg *config.Config) {
			cfg.AuthUsername, cfg.AuthPassword, cfg.TrustedProxies = "owner", "owner-password", proxies
		})
		for i := 0; i < limit+5; i++ {
			if env.do("POST", "/api/login", `{"username":"owner","password":"guess"}`, opts(i)).Code == http.StatusTooManyRequests {
				n++
			}
		}
		return n
	}
	forged := func(i int) reqOpt { return withHeader("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i)) }
	oneClient := func(i int) reqOpt {
		return func(r *http.Request) {
			forged(i)(r)
			r.Header.Add("X-Forwarded-For", "198.51.100.7")
		}
	}
	newPort := func(i int) reqOpt {
		return func(r *http.Request) { r.RemoteAddr = fmt.Sprintf("192.0.2.1:%d", 40000+i) }
	}
	for _, tc := range []struct {
		name    string
		proxies []string
		opts    func(int) reqOpt
		want    int
	}{
		{"forged X-Forwarded-For", nil, forged, 5},
		{"new connection each time", nil, newPort, 5},
		{"peer is not the configured proxy", []string{"10.0.0.0/8", "junk"}, forged, 5},
		{"separate clients behind a trusted proxy", []string{"192.0.2.1"}, forged, 0},
		{"one client behind a trusted proxy", []string{" 192.0.2.0/24 "}, oneClient, 5},
	} {
		if got := blocked(tc.proxies, tc.opts); got != tc.want {
			t.Errorf("%s: %d attempts blocked, want %d", tc.name, got, tc.want)
		}
	}
}

func TestRateLimitForwardedAddressesShareAPeerCap(t *testing.T) {
	rl := NewRateLimiter(60, map[string]int{"api": 2, "peer": 5})
	h := rateLimitMiddleware(rl, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	allowed := 0
	for i := 0; i < 10; i++ {
		req := httptest.NewRequest("GET", "/api/x", nil)
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code == 200 {
			allowed++
		}
	}
	if allowed != 5 {
		t.Errorf("%d requests allowed, want the peer cap of 5", allowed)
	}
}

func TestDeleteTorrentOnlyGamarrTorrents(t *testing.T) {
	ours, theirs := strings.Repeat("a", 40), strings.Repeat("c", 40)
	var deleted []string
	qb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "x"})
			fmt.Fprint(w, "Ok.")
		case "/api/v2/torrents/info":
			if r.Form.Get("category") == "games" {
				_ = json.NewEncoder(w).Encode([]map[string]any{{"hash": ours, "name": "n"}})
				return
			}
			fmt.Fprint(w, "[]")
		case "/api/v2/torrents/delete":
			deleted = append(deleted, r.Form.Get("hashes")+" "+r.Form.Get("deleteFiles"))
		}
	}))
	defer qb.Close()

	env := newTestEnv(t, func(cfg *config.Config) { cfg.QBURL, cfg.QBUser, cfg.QBPass = qb.URL, "u", "p" })
	env.addUser("root", "admin")
	_, user := env.addUser("bob", "user")
	for _, hash := range []string{"all", "ALL", ours + "|" + theirs, theirs, "nonsense"} {
		wantStatus(t, env.do("DELETE", "/api/downloads/torrent/"+url.PathEscape(hash), "", withSession(user)), 404)
	}
	if len(deleted) != 0 {
		t.Fatalf("qBittorrent was asked to delete %q", deleted)
	}
	wantStatus(t, env.do("DELETE", "/api/downloads/torrent/"+strings.ToUpper(ours), "", withSession(user)), 200)
	if len(deleted) != 1 || deleted[0] != ours+" true" {
		t.Fatalf("deleted %q, want only %s", deleted, ours)
	}
}

func TestCORSOriginMustMatchWholeHost(t *testing.T) {
	env := newTestEnv(t, nil)
	for origin, allowed := range map[string]bool{
		"https://example.com":                  true,
		"https://example.com.attacker.example": false,
		"https://attacker.example/example.com": false,
		"https://example.com:8443":             false,
		"null":                                 false,
	} {
		rr := env.do("GET", "/api/health", "", withHeader("Origin", origin))
		if got := rr.Header().Get("Access-Control-Allow-Credentials") == "true"; got != allowed {
			t.Errorf("origin %s: credentials allowed = %v, want %v", origin, got, allowed)
		}
	}
}
