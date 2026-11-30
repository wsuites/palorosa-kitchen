// Package wpexport pulls the day's orders from the store's WP All Export Pro
// saved export, the same flow as tools/orders-export: log into wp-admin,
// rewrite the export's delivery-date filter, trigger it through the cron key
// and download the XLSX. The export is filtered by delivery date, so it sees
// every order for that day no matter when it was created.
package wpexport

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/wsuites/palorosa-kitchen/apps/desktop/internal/antibot"
)

// Config are the store credentials and the saved export to run.
type Config struct {
	// Base is the site root, e.g. https://palorosabreakfast.com.
	Base     string
	User     string
	Password string
	// ExportID is the WP All Export saved export id.
	ExportID string
	// Cookies is a saved wp-admin session (the browser's Cookie header). When
	// it still opens wp-admin the form login is never posted, so a captcha
	// solved once in the browser is not asked again.
	Cookies string
	// SaveCookies receives the session cookies after a successful login, so
	// the next sync starts from the stored session.
	SaveCookies func(cookies string)
	// Progress reports the current step ("Iniciando sesión…", "Exportando…")
	// so the panel can show what the sync is doing instead of spinning.
	Progress func(step string)
	// CronKey is the WP All Export "Cron Job Key" (Settings).
	CronKey string
	// Token is the download token; empty derives it from the cron key.
	Token string
	// BrowserSession opens a real browser when the store's bot challenge
	// blocks a step: the cookies it grants are adopted and the step is
	// retried once. Nil keeps the plain HTTP behaviour.
	BrowserSession func(ctx context.Context) ([]*http.Cookie, error)
}

// Token is substr(md5(cronKey + exportId), 0, 16), what WP All Export expects.
func Token(cronKey, exportID string) string {
	sum := md5.Sum([]byte(cronKey + exportID))
	return hex.EncodeToString(sum[:])[:16]
}

// UserAgent is the browser the client presents. A browser session created to
// pass the store's bot challenge must announce the same one, since the host
// may tie its whitelist to it.
const UserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36"

var months = []string{"enero", "febrero", "marzo", "abril", "mayo", "junio", "julio", "agosto", "septiembre", "octubre", "noviembre", "diciembre"}

// StoreDate turns YYYY-MM-DD into the store's meta value, e.g. "4 octubre, 2026".
func StoreDate(iso string) (string, error) {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(iso))
	if err != nil {
		return "", fmt.Errorf("fecha inválida %q", iso)
	}
	return fmt.Sprintf("%d %s, %d", t.Day(), months[t.Month()-1], t.Year()), nil
}

// Client runs exports. One client keeps one wp-admin session.
type Client struct {
	cfg  Config
	http *http.Client
	// verified is set once the session is known to still open wp-admin, so a
	// range export does not re-check it for every day.
	verified bool
}

// New validates the config and builds a client.
func New(cfg Config) (*Client, error) {
	cfg.Base = strings.TrimRight(strings.TrimSpace(cfg.Base), "/")
	if cfg.ExportID == "" {
		cfg.ExportID = "1"
	}
	// A saved session is enough to run the export: the form login exists only
	// to obtain one when there is nothing stored.
	saved := parseCookiePairs(cfg.Cookies)
	switch {
	case cfg.Base == "":
		return nil, errors.New("falta la URL de la tienda (Ajustes)")
	case len(saved) == 0 && (cfg.User == "" || cfg.Password == ""):
		return nil, errors.New("faltan el usuario y la contraseña de WordPress (Ajustes)")
	case cfg.CronKey == "":
		return nil, errors.New("falta la Cron key de WP All Export (Ajustes)")
	}
	if cfg.Token == "" {
		cfg.Token = Token(cfg.CronKey, cfg.ExportID)
	}
	jar, _ := cookiejar.New(nil)
	client := &Client{cfg: cfg, http: &http.Client{Timeout: 60 * time.Second, Jar: jar}}
	client.loadCookies(cfg.Cookies)
	return client, nil
}

// SessionClient builds a client that only talks to wp-admin with a saved
// session. It is what Ajustes uses to check the pasted cookies without needing
// the export credentials.
func SessionClient(base, cookies string) *Client {
	cfg := Config{Base: strings.TrimRight(strings.TrimSpace(base), "/"), Cookies: cookies}
	jar, _ := cookiejar.New(nil)
	client := &Client{cfg: cfg, http: &http.Client{Timeout: 30 * time.Second, Jar: jar}}
	client.loadCookies(cookies)
	return client
}

// step reports progress to the caller, when it asked for it.
func (c *Client) step(text string) {
	if c.cfg.Progress != nil && text != "" {
		c.cfg.Progress(text)
	}
}

// loadCookies fills the jar from a saved session in any of the shapes a
// browser hands out: the "Cookie:" header value, a Netscape cookies.txt export
// or plain name=value lines. It reports whether any cookie was loaded.
func (c *Client) loadCookies(raw string) bool {
	pairs := parseCookiePairs(raw)
	if len(pairs) == 0 {
		return false
	}
	u, err := url.Parse(c.cfg.Base)
	if err != nil {
		return false
	}
	c.http.Jar.SetCookies(u, pairs)
	return true
}

// HasSession reports whether a cookie is loaded for the store.
func (c *Client) HasSession() bool {
	u, err := url.Parse(c.cfg.Base)
	if err != nil {
		return false
	}
	return len(c.http.Jar.Cookies(u)) > 0
}

// Session renders the jar as a "Cookie:" header value, which is what gets
// stored and pasted back.
func (c *Client) Session() string {
	u, err := url.Parse(c.cfg.Base)
	if err != nil {
		return ""
	}
	var parts []string
	for _, cookie := range c.http.Jar.Cookies(u) {
		parts = append(parts, cookie.Name+"="+cookie.Value)
	}
	sort.Strings(parts)
	return strings.Join(parts, "; ")
}

// parseCookiePairs reads every cookie in the blob, ignoring the attributes of
// full Set-Cookie lines and the columns of a Netscape file.
func parseCookiePairs(raw string) []*http.Cookie {
	seen := map[string]bool{}
	var out []*http.Cookie
	add := func(name, value string) {
		name = strings.TrimSpace(strings.TrimPrefix(name, "Cookie:"))
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" || strings.ContainsAny(name, " \t,;") || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, &http.Cookie{Name: name, Value: value})
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		// Netscape files mark HttpOnly cookies with a "#HttpOnly_" prefix; other
		// "#" lines are comments.
		if strings.HasPrefix(line, "#HttpOnly_") {
			line = strings.TrimPrefix(line, "#HttpOnly_")
		} else if strings.HasPrefix(line, "#") {
			continue
		}
		if line == "" {
			continue
		}
		// Netscape cookies.txt: domain, flag, path, secure, expiry, name, value.
		if fields := strings.Split(line, "\t"); len(fields) >= 7 {
			add(fields[5], strings.Join(fields[6:], "\t"))
			continue
		}
		for _, part := range strings.Split(strings.TrimPrefix(line, "Cookie:"), ";") {
			part = strings.TrimSpace(part)
			if part == "" || !strings.Contains(part, "=") {
				continue
			}
			name, value, _ := strings.Cut(part, "=")
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "path", "domain", "expires", "max-age", "secure", "httponly", "samesite":
				continue
			}
			add(name, value)
		}
	}
	return out
}

// looksLikeLoginPage reports a page that is the wp-login form. Some hosts
// answer /wp-admin/ with it instead of redirecting, so the URL alone is not
// enough to tell an open session from an expired one.
func looksLikeLoginPage(body []byte) bool {
	return strings.Contains(strings.ToLower(string(body)), `name="pwd"`)
}

// looksLikeCaptcha reports whether the page the store answered asks for a
// human check (reCAPTCHA, hCaptcha, Turnstile) instead of a password.
func looksLikeCaptcha(body []byte) bool {
	lower := strings.ToLower(string(body))
	for _, marker := range []string{"g-recaptcha", "recaptcha", "hcaptcha", "cf-turnstile", "challenge-platform", "sgcaptcha"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// SessionUser reads the WordPress user a saved session belongs to, for the
// label in Ajustes. The cookie value itself never leaves the app.
func SessionUser(cookies string) string {
	for _, cookie := range parseCookiePairs(cookies) {
		if !strings.HasPrefix(cookie.Name, "wordpress_logged_in") {
			continue
		}
		value := cookie.Value
		if decoded, err := url.QueryUnescape(value); err == nil {
			value = decoded
		}
		if user, _, ok := strings.Cut(value, "|"); ok && user != "" {
			return user
		}
	}
	return ""
}

func (c *Client) do(ctx context.Context, method, target string, form url.Values) (*http.Response, []byte, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "es-ES,es;q=0.9")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("no se pudo conectar con la tienda: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	return resp, raw, err
}

func (c *Client) loggedIn() bool {
	for _, path := range []string{"/wp-login.php", "/wp-admin/"} {
		u, _ := url.Parse(c.cfg.Base + path)
		for _, cookie := range c.http.Jar.Cookies(u) {
			if strings.HasPrefix(cookie.Name, "wordpress_logged_in") {
				return true
			}
		}
	}
	return false
}

// withRecovery runs step; when the store's bot challenge blocks it, it mints
// a browser-granted session once, adopts its cookies and retries the step.
func (c *Client) withRecovery(ctx context.Context, step func() error) error {
	err := step()
	var challenge *antibot.ChallengeError
	if err == nil || c.cfg.BrowserSession == nil || !errors.As(err, &challenge) {
		return err
	}
	if mintErr := c.mintSession(ctx); mintErr != nil {
		return errors.Join(err, fmt.Errorf("no se pudo verificar la conexión por navegador: %w", mintErr))
	}
	return step()
}

// mintSession adopts the cookies a verified browser was granted, as if the
// store had just sent them for the site root.
func (c *Client) mintSession(ctx context.Context) error {
	cookies, err := c.cfg.BrowserSession(ctx)
	if err != nil {
		return err
	}
	if len(cookies) == 0 {
		return nil
	}
	u, err := url.Parse(c.cfg.Base + "/")
	if err != nil {
		return err
	}
	c.http.Jar.SetCookies(u, cookies)
	return nil
}

// Login opens a wp-admin session, passing a bot challenge through the browser
// session when needed. A saved session that still works is reused, so the form
// is posted only when there is nothing stored or it expired.
func (c *Client) Login(ctx context.Context) error {
	return c.withRecovery(ctx, func() error { return c.login(ctx) })
}

func (c *Client) login(ctx context.Context) error {
	if c.verified {
		return nil
	}
	if c.HasSession() {
		c.step("Comprobando la sesión guardada de WordPress…")
		if err := c.probe(ctx); err == nil {
			c.verified = true
			return nil
		}
	}
	if c.cfg.User == "" || c.cfg.Password == "" {
		if c.HasSession() {
			return errors.New("la sesión guardada de WordPress caducó; entra a Ajustes → Tienda y toca «Conectar con la tienda»")
		}
		return errors.New("la tienda pide iniciar sesión y no hay una sesión guardada; entra a Ajustes → Tienda y toca «Conectar con la tienda»")
	}
	c.step("Iniciando sesión en la tienda…")
	loginURL := c.cfg.Base + "/wp-login.php"
	_, page, err := c.do(ctx, http.MethodGet, loginURL, nil)
	if err != nil {
		return err
	}
	u, _ := url.Parse(loginURL)
	c.http.Jar.SetCookies(u, []*http.Cookie{{Name: "wordpress_test_cookie", Value: "WP Cookie check"}})
	resp, body, err := c.do(ctx, http.MethodPost, loginURL, loginForm(page, c.cfg))
	if err != nil {
		return err
	}
	if !c.loggedIn() {
		// The store's bot challenge is named before blaming the password.
		if challenge := antibot.Error(resp, body); challenge != nil {
			return challenge
		}
		return loginFailure(resp, body)
	}
	c.verified = true
	// Keep the session, so the next sync (and the next app start) does not
	// post the password again.
	if c.cfg.SaveCookies != nil {
		if session := c.Session(); session != "" {
			c.cfg.SaveCookies(session)
		}
	}
	return nil
}

// probe asks wp-admin for a page and decides by where it lands: WordPress
// sends an expired session back to wp-login.php.
func (c *Client) probe(ctx context.Context) error {
	resp, body, err := c.do(ctx, http.MethodGet, c.cfg.Base+"/wp-admin/", nil)
	if err != nil {
		return err
	}
	if looksLikeCaptcha(body) {
		return errors.New("la tienda pidió un captcha para wp-admin")
	}
	if resp.StatusCode != http.StatusOK || strings.Contains(strings.ToLower(resp.Request.URL.Path), "wp-login") || looksLikeLoginPage(body) {
		return errors.New("la sesión guardada ya no vale")
	}
	return nil
}

// Verify reports whether the stored cookies still open wp-admin, with a
// message the panel can show as is.
func (c *Client) Verify(ctx context.Context) (bool, string) {
	if !c.HasSession() {
		return false, "No hay una sesión guardada."
	}
	c.step("Comprobando la sesión de WordPress…")
	resp, body, err := c.do(ctx, http.MethodGet, c.cfg.Base+"/wp-admin/", nil)
	if err != nil {
		return false, "No pudimos llegar a la tienda: " + err.Error()
	}
	if looksLikeCaptcha(body) {
		return false, "La tienda pidió un captcha. Resuélvelo en el navegador y vuelve a pegar la cookie."
	}
	final := strings.ToLower(resp.Request.URL.Path)
	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		return false, fmt.Sprintf("La tienda bloqueó la comprobación (HTTP %d).", resp.StatusCode)
	case strings.Contains(final, "wp-login"):
		return false, "La sesión no está abierta: WordPress pide iniciar sesión otra vez."
	case looksLikeLoginPage(body):
		return false, "La sesión no está abierta: WordPress pide iniciar sesión otra vez."
	case resp.StatusCode != http.StatusOK:
		return false, fmt.Sprintf("WordPress respondió HTTP %d al comprobar la sesión.", resp.StatusCode)
	}
	c.verified = true
	return true, "La sesión sigue abierta."
}

// loginForm collects the login form's own fields (some security plugins add
// nonces) and overlays the credentials.
func loginForm(page []byte, cfg Config) url.Values {
	values := url.Values{}
	for _, candidate := range formPattern.FindAllString(string(page), -1) {
		if !strings.Contains(candidate, `name="log"`) {
			continue
		}
		for _, f := range parseFields(candidate) {
			if f.name != "log" && f.name != "pwd" {
				values.Set(f.name, f.value)
			}
		}
		break
	}
	values.Set("log", cfg.User)
	values.Set("pwd", cfg.Password)
	values.Set("wp-submit", "Acceder")
	values.Set("redirect_to", cfg.Base+"/wp-admin/")
	values.Set("testcookie", "1")
	return values
}

// loginFailure explains why the form login did not open a session, naming a
// captcha or a firewall instead of blaming the password.
func loginFailure(resp *http.Response, body []byte) error {
	if m := loginErrorPattern.FindStringSubmatch(string(body)); m != nil {
		text := strings.Join(strings.Fields(html.UnescapeString(htmlTagPattern.ReplaceAllString(m[1], " "))), " ")
		text = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(text, "Error:"), "ERROR:"))
		if text != "" {
			return errors.New("WordPress respondió: " + text)
		}
	}
	switch {
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("la tienda bloqueó el inicio de sesión (HTTP %d): puede ser su firewall o un captcha", resp.StatusCode)
	case looksLikeCaptcha(body):
		return errors.New("la tienda pidió un captcha al iniciar sesión y desde el programa no se puede resolver: entra a Ajustes → Tienda y toca «Conectar con la tienda»")
	}
	return fmt.Errorf("WordPress no abrió sesión (HTTP %d); revisa el usuario y la contraseña o conecta la sesión desde Ajustes → Tienda", resp.StatusCode)
}

type field struct{ name, value string }

var (
	formPattern     = regexp.MustCompile(`(?is)<form\b.*?</form>`)
	inputPattern    = regexp.MustCompile(`(?i)<input\b[^>]*>`)
	selectPattern   = regexp.MustCompile(`(?is)<select\b[^>]*name\s*=\s*"([^"]+)"[^>]*>(.*?)</select>`)
	textareaPattern = regexp.MustCompile(`(?is)<textarea\b[^>]*name\s*=\s*"([^"]+)"[^>]*>(.*?)</textarea>`)
	optionSelected  = regexp.MustCompile(`(?i)<option\b[^>]*\bselected\b[^>]*>`)
	checkedPattern  = regexp.MustCompile(`(?i)\bchecked\b`)
	whereDate       = regexp.MustCompile(`meta\.meta_value = '[^']*'`)
	// loginErrorPattern is the message WordPress prints in #login_error when
	// it refuses the credentials.
	loginErrorPattern = regexp.MustCompile(`(?s)<div[^>]*id="login_error"[^>]*>(.*?)</div>`)
	htmlTagPattern    = regexp.MustCompile(`<[^>]+>`)
)

func attr(tag, name string) (string, bool) {
	m := regexp.MustCompile(`(?i)\b` + name + `\s*=\s*"([^"]*)"`).FindStringSubmatch(tag)
	if m == nil {
		return "", false
	}
	return html.UnescapeString(m[1]), true
}

func parseFields(form string) []field {
	var fields []field
	for _, tag := range inputPattern.FindAllString(form, -1) {
		name, ok := attr(tag, "name")
		if !ok || name == "" {
			continue
		}
		kind, _ := attr(tag, "type")
		kind = strings.ToLower(kind)
		switch kind {
		case "submit", "button", "file", "image", "reset":
			continue
		case "checkbox", "radio":
			if checkedPattern.MatchString(tag) {
				value, ok := attr(tag, "value")
				if !ok {
					value = "on"
				}
				fields = append(fields, field{name, value})
			}
			continue
		}
		value, _ := attr(tag, "value")
		fields = append(fields, field{name, value})
	}
	for _, m := range selectPattern.FindAllStringSubmatch(form, -1) {
		value := ""
		if option := optionSelected.FindString(m[2]); option != "" {
			value, _ = attr(option, "value")
		}
		fields = append(fields, field{html.UnescapeString(m[1]), value})
	}
	for _, m := range textareaPattern.FindAllStringSubmatch(form, -1) {
		fields = append(fields, field{html.UnescapeString(m[1]), html.UnescapeString(m[2])})
	}
	return fields
}

// setStoreDate points the export's delivery-date filter at storeDate. It
// reports whether the filter was found, so a changed export is not run blind.
func setStoreDate(fields []field, storeDate string) ([]field, bool) {
	found := false
	out := make([]field, len(fields))
	for i, f := range fields {
		switch f.name {
		case "wp_all_export_value[1]":
			f.value = storeDate
		case "filter_rules_hierarhy":
			var rules []map[string]any
			if err := json.Unmarshal([]byte(f.value), &rules); err == nil {
				for _, rule := range rules {
					if rule["element"] == "cf_Seleccionar una Fecha" {
						rule["value"] = storeDate
						found = true
					}
				}
				if raw, err := json.Marshal(rules); err == nil {
					f.value = string(raw)
				}
			}
		case "whereclause":
			f.value = whereDate.ReplaceAllLiteralString(f.value, "meta.meta_value = '"+storeDate+"'")
		}
		out[i] = f
	}
	return out, found
}

// SetDeliveryDate rewrites the saved export's delivery-date filter, passing a
// bot challenge through the browser session when needed.
func (c *Client) SetDeliveryDate(ctx context.Context, storeDate string) error {
	return c.withRecovery(ctx, func() error { return c.setDeliveryDate(ctx, storeDate) })
}

func (c *Client) setDeliveryDate(ctx context.Context, storeDate string) error {
	resp, page, err := c.do(ctx, http.MethodGet, c.cfg.Base+"/wp-admin/admin.php?page=pmxe-admin-manage", nil)
	if err != nil {
		return err
	}
	if err := antibot.Error(resp, page); err != nil {
		return err
	}
	id := regexp.QuoteMeta(c.cfg.ExportID)
	nonce := regexp.MustCompile(`id=` + id + `(?:&#038;|&amp;|&)action=options(?:&#038;|&amp;|&)_wpnonce_options=([a-f0-9]+)`).FindSubmatch(page)
	if nonce == nil {
		if strings.Contains(strings.ToLower(string(page)), "wp-login.php") {
			return errors.New("WordPress cerró la sesión antes de preparar el export; vuelve a conectar la sesión en Ajustes → Tienda")
		}
		return fmt.Errorf("no se encontró el export %s en WP All Export (¿id incorrecto o usuario sin permisos?)", c.cfg.ExportID)
	}
	optionsURL := fmt.Sprintf("%s/wp-admin/admin.php?page=pmxe-admin-manage&id=%s&action=options&_wpnonce_options=%s", c.cfg.Base, url.QueryEscape(c.cfg.ExportID), nonce[1])
	resp, page, err = c.do(ctx, http.MethodGet, optionsURL, nil)
	if err != nil {
		return err
	}
	if err := antibot.Error(resp, page); err != nil {
		return err
	}
	var form string
	for _, candidate := range formPattern.FindAllString(string(page), -1) {
		if strings.Contains(candidate, "filter_rules_hierarhy") {
			form = candidate
			break
		}
	}
	if form == "" {
		return errors.New("no se encontró el formulario de opciones del export")
	}
	fields, found := setStoreDate(parseFields(form), storeDate)
	if !found {
		return errors.New("el export no tiene el filtro «Seleccionar una Fecha»; revisa el export en WP All Export")
	}
	values := url.Values{}
	for _, f := range fields {
		values.Add(f.name, f.value)
	}
	resp, _, err = c.do(ctx, http.MethodPost, optionsURL, values)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("WordPress rechazó el cambio de fecha del export (HTTP %d)", resp.StatusCode)
	}
	return nil
}

// Run triggers the export and waits until WP All Export reports it complete,
// passing a bot challenge through the browser session when needed.
func (c *Client) Run(ctx context.Context) error {
	return c.withRecovery(ctx, func() error { return c.run(ctx) })
}

func (c *Client) run(ctx context.Context) error {
	query := "export_key=" + url.QueryEscape(c.cfg.CronKey) + "&export_id=" + url.QueryEscape(c.cfg.ExportID)
	c.step("Lanzando WP All Export…")
	resp, body, err := c.do(ctx, http.MethodGet, c.cfg.Base+"/wp-load.php?"+query+"&action=trigger", nil)
	if err != nil {
		return err
	}
	if err := antibot.Error(resp, body); err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("WP All Export no aceptó la Cron key (HTTP %d): %s", resp.StatusCode, snippet(body))
	}
	for attempt := 0; attempt < 30; attempt++ {
		c.step("WP All Export trabajando…")
		resp, body, err := c.do(ctx, http.MethodGet, c.cfg.Base+"/wp-load.php?"+query+"&action=processing", nil)
		if err != nil {
			return err
		}
		if err := antibot.Error(resp, body); err != nil {
			return err
		}
		if strings.Contains(string(body), "complete") {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return errors.New("WP All Export no terminó el export a tiempo")
}

// Download fetches the last generated file, passing a bot challenge through
// the browser session when needed.
func (c *Client) Download(ctx context.Context) ([]byte, error) {
	var data []byte
	err := c.withRecovery(ctx, func() error {
		var downloadErr error
		data, downloadErr = c.download(ctx)
		return downloadErr
	})
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (c *Client) download(ctx context.Context) ([]byte, error) {
	target := fmt.Sprintf("%s/wp-load.php?security_token=%s&export_id=%s&action=get_data", c.cfg.Base, url.QueryEscape(c.cfg.Token), url.QueryEscape(c.cfg.ExportID))
	resp, body, err := c.do(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		if err := antibot.Error(resp, body); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("no se pudo descargar el export (HTTP %d)", resp.StatusCode)
	}
	return body, nil
}

// Rows runs the export for one delivery date (YYYY-MM-DD) and returns the
// sheet rows, header first. The session is opened (or reused) on first use;
// each step passes a bot challenge through the browser session when needed.
func (c *Client) Rows(ctx context.Context, isoDate string) ([][]string, error) {
	storeDate, err := StoreDate(isoDate)
	if err != nil {
		return nil, err
	}
	if err := c.Login(ctx); err != nil {
		return nil, err
	}
	c.step("Preparando el export del " + isoDate + "…")
	if err := c.SetDeliveryDate(ctx, storeDate); err != nil {
		return nil, err
	}
	if err := c.Run(ctx); err != nil {
		return nil, err
	}
	c.step("Descargando el export del " + isoDate + "…")
	data, err := c.Download(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := ReadXLSX(data)
	if err != nil {
		return nil, fmt.Errorf("el export no es un Excel válido: %w", err)
	}
	return rows, nil
}

func snippet(body []byte) string {
	text := strings.Join(strings.Fields(string(body)), " ")
	if len(text) > 120 {
		text = text[:120] + "…"
	}
	return text
}
