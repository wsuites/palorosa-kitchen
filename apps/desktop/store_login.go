package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wsuites/palorosa-kitchen/apps/desktop/internal/config"
	"github.com/wsuites/palorosa-kitchen/apps/desktop/internal/panelserver"
	"github.com/wsuites/palorosa-kitchen/apps/desktop/internal/settings"
	"github.com/wsuites/palorosa-kitchen/apps/desktop/internal/toast"
	"github.com/wsuites/palorosa-kitchen/apps/desktop/internal/webcookies"
	"github.com/wsuites/palorosa-kitchen/apps/desktop/internal/window"
	"github.com/wsuites/palorosa-kitchen/apps/desktop/internal/wpexport"
)

// storeLoginTimeout bounds the in-app login. The window is back on the panel
// before this, either with the session or with the reason it failed.
const storeLoginTimeout = 5 * time.Minute

// storeLoginPoll is how often the embedded browser's cookie store is checked
// while the operator signs in.
const storeLoginPoll = 2 * time.Second

// storeLoginFlow owns the WordPress login inside the app window: the operator
// signs in (captcha included) and the session the embedded browser stored is
// captured and saved, so nothing is copied by hand.
type storeLoginFlow struct {
	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	detail  string
	valid   bool
	done    bool
}

var storeLogin storeLoginFlow

// startStoreLogin navigates the window to the store's wp-login and waits for
// the session. It returns as soon as the login page is on its way.
func (f *storeLoginFlow) start(cfg config.Config, store *settings.Store) error {
	if store == nil {
		return errors.New("la configuración no está disponible")
	}
	wp := config.ResolveWP(store.Values())
	base := strings.TrimRight(wp.AdminURL, "/")
	parsed, err := url.Parse(base)
	if err != nil || parsed.Hostname() == "" {
		return errors.New("la URL de la tienda no es válida (Ajustes → Tienda)")
	}
	profile, err := webcookies.ProfileDir()
	if err != nil {
		return err
	}
	// Do not strand the window on an unreachable store: check the login page
	// before navigating away from the panel.
	check, cancelCheck := context.WithTimeout(context.Background(), 15*time.Second)
	err = reachable(check, base+"/wp-login.php")
	cancelCheck()
	if err != nil {
		return fmt.Errorf("no pudimos abrir el login de la tienda: %w", err)
	}

	f.mu.Lock()
	if f.running {
		f.mu.Unlock()
		return errors.New("ya hay un inicio de sesión en curso")
	}
	ctx, cancel := context.WithTimeout(context.Background(), storeLoginTimeout)
	f.running = true
	f.cancel = cancel
	f.detail = ""
	f.valid = false
	f.done = false
	f.mu.Unlock()

	window.AddPageScript(storeLoginBarScript(parsed.Hostname()))
	window.Navigate(base + "/wp-login.php")
	window.Show()

	homeURL := fmt.Sprintf("http://127.0.0.1:%d/#ajustes", cfg.PanelPort)
	go func() {
		defer cancel()
		session, detail := captureStoreSession(ctx, base, parsed.Hostname(), profile)
		valid := false
		if session != "" {
			values := store.Values()
			values.WP.AdminCookies = session
			if err := store.Update(values); err != nil {
				detail = "No pudimos guardar la sesión: " + err.Error()
			} else {
				valid = true
				detail = "Sesión conectada y verificada. La tienda ya no te va a pedir el login."
				toast.Show("Palorosa Kitchen", "Sesión de WordPress conectada.")
			}
		}
		f.finish(detail, valid)
		window.Navigate(homeURL)
		window.Show()
	}()
	return nil
}

// finish stores the outcome and drops the pending state.
func (f *storeLoginFlow) finish(detail string, valid bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = false
	f.cancel = nil
	f.detail = detail
	f.valid = valid
	f.done = true
}

// last returns the outcome of the last attempt, if there is one.
func (f *storeLoginFlow) last() (detail string, valid bool, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.detail, f.valid, f.done
}

// reset forgets the last outcome, so a manual check or a new paste is not
// mixed with an old message.
func (f *storeLoginFlow) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.detail = ""
	f.valid = false
	f.done = false
}

// cancelThis aborts the login in flight (the bar's button).
func (f *storeLoginFlow) cancelThis() {
	f.mu.Lock()
	cancel := f.cancel
	f.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// cancelStoreLogin is bound to the page as palorosaStoreLoginCancel.
func cancelStoreLogin() {
	storeLogin.cancelThis()
}

// captureStoreSession waits for the embedded browser to hold a WordPress
// session and verifies it before accepting it. Verifying only happens when the
// cookie changes, so the store is not hit while the operator is typing.
func captureStoreSession(ctx context.Context, base, host, profile string) (string, string) {
	seen := ""
	verifyFailures := 0
	readFailures := 0
	lastReadError := ""
	var lastAttempt time.Time
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return "", "El login no terminó a tiempo. Probá de nuevo o pegá la cookie a mano."
			}
			return "", "Cancelaste el inicio de sesión."
		case <-time.After(storeLoginPoll):
		}
		cookies, err := webcookies.Read(ctx, profile, host)
		if err != nil {
			if errors.Is(err, webcookies.ErrUnsupportedEncryption) {
				return "", "El navegador interno guarda la sesión con un cifrado que la app no puede leer. Pegá la cookie a mano."
			}
			readFailures++
			lastReadError = err.Error()
			// A locked store is normal for a moment; a minute of failures is
			// not, so stop and ask for the manual paste.
			if readFailures >= 30 {
				return "", "No pudimos leer la sesión del navegador: " + lastReadError + " Pegá la cookie a mano."
			}
			continue
		}
		readFailures = 0
		login := webcookies.LoggedIn(cookies)
		if login == "" {
			continue
		}
		if login != seen {
			verifyFailures = 0
			seen = login
		} else if time.Since(lastAttempt) < 8*time.Second {
			// Re-check the same cookie after a pause: a fresh session can need
			// a moment to settle in the store.
			continue
		}
		lastAttempt = time.Now()
		session := webcookies.Header(cookies)
		valid, detail := wpexport.SessionClient(base, session).Verify(ctx)
		if valid {
			return session, detail
		}
		// The cookie is there but the store refuses it from Go: waiting longer
		// will not change that, so report it instead of hanging the window.
		verifyFailures++
		if verifyFailures >= 2 {
			return "", detail + " Probá de nuevo o pegá la cookie a mano."
		}
	}
}

// storeSessionInfo is the state the panel's session card reads, combining the
// saved cookies with the outcome of the last in-app login.
func storeSessionInfo(store *settings.Store, login *storeLoginFlow) panelserver.StoreSession {
	info := panelserver.StoreSession{}
	if store != nil {
		if cookies := store.Values().WP.AdminCookies; strings.TrimSpace(cookies) != "" {
			info = panelserver.StoreSession{Stored: true, User: wpexport.SessionUser(cookies)}
		}
	}
	if login != nil {
		if detail, valid, ok := login.last(); ok {
			info.Detail = detail
			info.Valid = valid || info.Valid
			info.Checked = true
		}
	}
	return info
}

// reachable reports whether the store's login page answers, so an offline
// machine does not leave the window on a browser error page.
func reachable(ctx context.Context, target string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	// The store's front proxy rejects scripted clients on wp-login.php.
	request.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36")
	request.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	client := &http.Client{Timeout: 12 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		return fmt.Errorf("la tienda respondió %s", response.Status)
	}
	return nil
}

// storeLoginBarScript builds the small bar shown on the store's login page: it
// explains that the session is taken automatically and gives a way back.
func storeLoginBarScript(host string) string {
	return `(function () {
  if (window.__palorosaStoreLogin) { return; }
  if (location.hostname !== ` + jsString(host) + `) { return; }
  window.__palorosaStoreLogin = true;
  function build() {
    if (!document.body || document.getElementById('__palorosa_store_login')) { return; }
    var bar = document.createElement('div');
    bar.id = '__palorosa_store_login';
    bar.setAttribute('style', 'position:fixed;left:0;right:0;bottom:0;z-index:2147483647;display:flex;align-items:center;gap:12px;padding:10px 16px;background:#fffaf5;border-top:1px solid #e3b8a6;color:#6a4b20;font:13px/1.4 "Segoe UI",system-ui,sans-serif;box-shadow:0 -6px 18px rgba(80,55,25,.12)');
    var text = document.createElement('span');
    text.textContent = 'Entra con tu usuario de WordPress. Al terminar, la cocina toma la sesión sola y vuelve al panel.';
    var back = document.createElement('button');
    back.type = 'button';
    back.textContent = 'Cancelar y volver';
    back.setAttribute('style', 'margin-left:auto;border:1px solid #e3b8a6;background:transparent;color:#a55d26;font:600 12px/1 "Segoe UI",system-ui,sans-serif;padding:8px 12px;border-radius:8px;cursor:pointer;white-space:nowrap');
    back.addEventListener('click', function () {
      if (typeof window.palorosaStoreLoginCancel === 'function') { window.palorosaStoreLoginCancel(); }
    });
    bar.appendChild(text);
    bar.appendChild(back);
    document.body.appendChild(bar);
    document.body.style.paddingBottom = '68px';
  }
  if (document.readyState === 'loading') { document.addEventListener('DOMContentLoaded', build); } else { build(); }
})();`
}

// jsString quotes a value for the injected script.
func jsString(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

// bindStoreLogin exposes the login bar's cancel button to Go. Call it once the
// window exists.
func bindStoreLogin() {
	if err := window.Bind("palorosaStoreLoginCancel", cancelStoreLogin); err != nil {
		fmt.Fprintln(os.Stderr, "store login bind:", err)
	}
}
