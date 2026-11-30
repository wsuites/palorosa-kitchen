package panelserver

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// handleStoreSessionGet reports whether a WordPress session is stored for the
// order sync. It never returns the cookie itself.
func (s *Server) handleStoreSessionGet(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.StoreSession == nil {
		writeJSON(w, http.StatusOK, StoreSession{})
		return
	}
	writeJSON(w, http.StatusOK, s.cfg.StoreSession())
}

// handleStoreSessionSave stores the cookie header pasted from the browser and
// verifies it against wp-admin, so the answer already says whether the sync can
// use it. An invalid cookie is saved anyway: the operator may be fixing it and
// the panel shows what WordPress answered.
func (s *Server) handleStoreSessionSave(w http.ResponseWriter, r *http.Request) {
	if s.cfg.SaveStoreSession == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "No disponible"})
		return
	}
	var payload struct {
		Cookies string `json:"cookies"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "No pudimos leer el cuerpo"})
		return
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Invalid JSON body"})
		return
	}
	if strings.TrimSpace(payload.Cookies) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "Pega la cookie de una sesión abierta en el navegador"})
		return
	}
	info, err := s.cfg.SaveStoreSession(payload.Cookies)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.Publish("settings")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": info})
}

// handleStoreSessionCheck verifies the session already stored, without asking
// the operator to paste it again.
func (s *Server) handleStoreSessionCheck(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.CheckStoreSession == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "No disponible"})
		return
	}
	info, err := s.cfg.CheckStoreSession()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": info})
}

// handleStoreSessionDelete drops the saved session.
func (s *Server) handleStoreSessionDelete(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.ClearStoreSession == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "No disponible"})
		return
	}
	if err := s.cfg.ClearStoreSession(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.Publish("settings")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": StoreSession{}})
}

// handleStoreLogin opens the store's wp-login in the default browser, where
// the operator solves the captcha and copies the cookie back.
func (s *Server) handleStoreLogin(w http.ResponseWriter, _ *http.Request) {
	if s.cfg.OpenStoreLogin == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "No disponible"})
		return
	}
	if err := s.cfg.OpenStoreLogin(); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "opened": true})
}
