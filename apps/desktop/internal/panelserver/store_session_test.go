package panelserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStoreSessionRoutes pins the Ajustes session card: saving verifies and
// stores, the read never returns the cookie, and deleting clears it.
func TestStoreSessionRoutes(t *testing.T) {
	server, _, _ := newTestServer(t)
	saved := ""
	server.cfg.StoreSession = func() StoreSession {
		return StoreSession{Stored: saved != "", User: "ana"}
	}
	server.cfg.SaveStoreSession = func(cookies string) (StoreSession, error) {
		saved = cookies
		return StoreSession{Stored: true, Valid: true, User: "ana", Checked: true, Detail: "La sesión sigue abierta."}, nil
	}
	server.cfg.ClearStoreSession = func() error {
		saved = ""
		return nil
	}

	save := httptest.NewRecorder()
	server.Handler().ServeHTTP(save, loopback(httptest.NewRequest(
		http.MethodPost, "/api/panel/store/session",
		strings.NewReader(`{"cookies":"wordpress_logged_in_abc=ana%7C1"}`),
	)))
	if save.Code != http.StatusOK {
		t.Fatalf("save = %d, body %s", save.Code, save.Body)
	}
	if saved == "" {
		t.Fatal("the cookie did not reach the store")
	}
	var result struct {
		Session StoreSession `json:"session"`
	}
	decode(t, save, &result)
	if !result.Session.Stored || !result.Session.Valid || result.Session.User != "ana" {
		t.Fatalf("session = %+v", result.Session)
	}

	read := httptest.NewRecorder()
	server.Handler().ServeHTTP(read, loopback(httptest.NewRequest(http.MethodGet, "/api/panel/store/session", nil)))
	if read.Code != http.StatusOK {
		t.Fatalf("get = %d", read.Code)
	}
	if strings.Contains(read.Body.String(), "wordpress_logged_in") {
		t.Fatalf("the session cookie leaked to the panel: %s", read.Body)
	}

	clear := httptest.NewRecorder()
	server.Handler().ServeHTTP(clear, loopback(httptest.NewRequest(http.MethodDelete, "/api/panel/store/session", nil)))
	if clear.Code != http.StatusOK || saved != "" {
		t.Fatalf("delete = %d, saved %q", clear.Code, saved)
	}
}

// TestStoreSessionRejectsEmptyCookie keeps the button honest: an empty paste
// is a client mistake, not a saved session.
func TestStoreSessionRejectsEmptyCookie(t *testing.T) {
	server, _, _ := newTestServer(t)
	server.cfg.SaveStoreSession = func(string) (StoreSession, error) {
		t.Fatal("an empty cookie must not be stored")
		return StoreSession{}, nil
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, loopback(httptest.NewRequest(
		http.MethodPost, "/api/panel/store/session", strings.NewReader(`{"cookies":"   "}`),
	)))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body)
	}
}
