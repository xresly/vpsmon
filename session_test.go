package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Login sessions are permanent: no server-side expiry, persisted
// across restarts, revoked only by logout or a credential change.

func newSessionTestApp(t *testing.T, dir string) *App {
	t.Helper()
	hash, err := hashPassword("secret")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &AppConfig{
		Version:   1,
		Web:       WebConfig{Port: 48096, Username: "admin", Password: hash},
		StateFile: filepath.Join(dir, "state.json"),
	}
	cfg.applyDefaults()
	return newApp(filepath.Join(dir, "config.json"), cfg)
}

func loginForTest(t *testing.T, a *App) string {
	t.Helper()
	form := url.Values{"username": {"admin"}, "password": {"secret"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("login: got status %d, want %d", rec.Code, http.StatusSeeOther)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "vpsmon_session" {
			if c.MaxAge != sessionCookieMaxAge {
				t.Fatalf("cookie MaxAge = %d, want %d (permanent)", c.MaxAge, sessionCookieMaxAge)
			}
			return c.Value
		}
	}
	t.Fatal("login did not set a session cookie")
	return ""
}

func getWithSession(a *App, path, sid string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(&http.Cookie{Name: "vpsmon_session", Value: sid})
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	return rec
}

func TestSessionPermanentAndSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	a := newSessionTestApp(t, dir)
	sid := loginForTest(t, a)

	// Authenticated requests re-issue the cookie so its
	// browser-side lifetime keeps sliding forward.
	rec := getWithSession(a, "/", sid)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: got %d, want 200", rec.Code)
	}
	reissued := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == "vpsmon_session" && c.Value == sid && c.MaxAge == sessionCookieMaxAge {
			reissued = true
		}
	}
	if !reissued {
		t.Fatal("GET / did not re-issue the session cookie")
	}

	// The persisted file holds live tokens: it must be 0600.
	fi, err := os.Stat(filepath.Join(dir, "sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("sessions.json perm = %o, want 600", fi.Mode().Perm())
	}

	// Even a session created a decade ago stays valid, and a
	// restart (fresh App over the same state dir) keeps it.
	a.mu.Lock()
	a.sessions[sid].CreatedAt = time.Now().AddDate(-10, 0, 0)
	a.saveSessionsLocked()
	a.mu.Unlock()
	a2 := newSessionTestApp(t, dir)
	if rec := getWithSession(a2, "/", sid); rec.Code != http.StatusOK {
		t.Fatalf("after restart GET /: got %d, want 200", rec.Code)
	}
}

func TestLogoutRevokesPersistedSession(t *testing.T) {
	dir := t.TempDir()
	a := newSessionTestApp(t, dir)
	sid := loginForTest(t, a)

	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	req.AddCookie(&http.Cookie{Name: "vpsmon_session", Value: sid})
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)

	a2 := newSessionTestApp(t, dir)
	if rec := getWithSession(a2, "/", sid); rec.Code != http.StatusSeeOther {
		t.Fatalf("after logout+restart GET /: got %d, want redirect to /login", rec.Code)
	}
}

func TestPasswordChangeRevokesOtherSessions(t *testing.T) {
	dir := t.TempDir()
	a := newSessionTestApp(t, dir)
	keep := loginForTest(t, a)
	other := loginForTest(t, a)

	a.mu.RLock()
	csrf := a.sessions[keep].CSRF
	a.mu.RUnlock()
	form := url.Values{
		"csrf":          {csrf},
		"username":      {"admin"},
		"new_password":  {"newsecret"},
		"new_password2": {"newsecret"},
	}
	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: "vpsmon_session", Value: keep})
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("POST /settings: got %d, want redirect", rec.Code)
	}

	if rec := getWithSession(a, "/", keep); rec.Code != http.StatusOK {
		t.Fatalf("current session after password change: got %d, want 200", rec.Code)
	}
	if rec := getWithSession(a, "/", other); rec.Code != http.StatusSeeOther {
		t.Fatalf("other session after password change: got %d, want redirect to /login", rec.Code)
	}
	// The revocation is persisted, not just in memory.
	a2 := newSessionTestApp(t, dir)
	if rec := getWithSession(a2, "/", other); rec.Code != http.StatusSeeOther {
		t.Fatalf("other session after restart: got %d, want redirect to /login", rec.Code)
	}
}
