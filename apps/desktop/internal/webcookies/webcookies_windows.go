//go:build windows

// Package webcookies reads the cookies the embedded WebView2 profile stores on
// disk. The app navigates its own window to the store's wp-login, the operator
// signs in (captcha included) and this package hands the resulting WordPress
// session back to Go, so nothing has to be copied by hand.
package webcookies

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unsafe"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/sys/windows"
)

// ErrNoProfile means the embedded browser has not stored anything yet.
var ErrNoProfile = errors.New("el navegador interno todavía no guardó cookies")

// ErrUnsupportedEncryption means the profile uses an encryption this app
// cannot read (Chromium's app-bound v20 scheme). The panel then falls back to
// pasting the cookie by hand.
var ErrUnsupportedEncryption = errors.New("el navegador guarda las cookies con un cifrado que la app no puede leer")

// CRYPTPROTECT_UI_FORBIDDEN keeps DPAPI from showing a prompt.
const cryptProtectUIForbidden = 0x1

// Cookie is one stored cookie.
type Cookie struct {
	Host    string
	Name    string
	Value   string
	Expires time.Time
}

// ProfileDir is where WebView2 keeps the embedded profile: a folder named after
// the executable under %APPDATA%, with the browser profile inside.
func ProfileDir() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return "", errors.New("APPDATA no está definido")
	}
	return filepath.Join(appData, filepath.Base(executable), "EBWebView"), nil
}

// Read returns the cookies stored for host, or for a domain that covers it
// (a ".example.com" cookie applies to "www.example.com"). Expired cookies are
// skipped.
func Read(ctx context.Context, profileDir, host string) ([]Cookie, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return nil, errors.New("falta el dominio de la tienda")
	}
	db, err := openCookieDB(profileDir)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, `SELECT host_key, name, value, encrypted_value, expires_utc FROM cookies`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var key []byte
	var keyErr error
	keyLoaded := false
	unsupported := 0
	now := time.Now()
	var out []Cookie
	for rows.Next() {
		var hostKey, name, plain string
		var encrypted []byte
		var expiresUTC int64
		if err := rows.Scan(&hostKey, &name, &plain, &encrypted, &expiresUTC); err != nil {
			return nil, err
		}
		if !matchesHost(hostKey, host) {
			continue
		}
		if expiresUTC > 0 {
			if webkitTime(expiresUTC).Before(now) {
				continue
			}
		}
		value := plain
		if value == "" && len(encrypted) > 0 {
			if !keyLoaded {
				key, keyErr = loadKey(profileDir)
				keyLoaded = true
			}
			if keyErr != nil {
				if errors.Is(keyErr, ErrUnsupportedEncryption) {
					return nil, keyErr
				}
				continue
			}
			value, err = decryptValue(key, hostKey, encrypted)
			if err != nil {
				if errors.Is(err, ErrUnsupportedEncryption) {
					unsupported++
				}
				continue
			}
		}
		if value == "" {
			continue
		}
		expires := time.Time{}
		if expiresUTC > 0 {
			expires = webkitTime(expiresUTC)
		}
		out = append(out, Cookie{Host: hostKey, Name: name, Value: value, Expires: expires})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 && unsupported > 0 {
		return nil, ErrUnsupportedEncryption
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Header renders the cookies as a "Cookie:" header value, which is what the
// exporter stores and sends.
func Header(cookies []Cookie) string {
	parts := make([]string, 0, len(cookies))
	for _, cookie := range cookies {
		parts = append(parts, cookie.Name+"="+cookie.Value)
	}
	return strings.Join(parts, "; ")
}

// LoggedIn returns the value of the WordPress "wordpress_logged_in_*" cookie,
// the one that proves the browser has an open session. Empty means the
// operator has not signed in yet.
func LoggedIn(cookies []Cookie) string {
	for _, cookie := range cookies {
		if strings.HasPrefix(cookie.Name, "wordpress_logged_in_") && cookie.Value != "" {
			return cookie.Value
		}
	}
	return ""
}

// webkitTime turns a WebKit/Chromium timestamp (microseconds since 1601) into a
// time. The seconds subtraction keeps the conversion inside int64; multiplying
// the raw value by a microsecond overflows.
func webkitTime(micros int64) time.Time {
	const unixEpochMicros = 11644473600000000 // 1970-01-01 in that epoch
	return time.Unix((micros-unixEpochMicros)/1_000_000, 0)
}

// matchesHost reports whether a stored host key applies to host. Chromium
// stores a leading dot on domain-wide cookies.
func matchesHost(hostKey, host string) bool {
	key := strings.TrimPrefix(strings.ToLower(hostKey), ".")
	if key == "" {
		return false
	}
	return host == key || strings.HasSuffix(host, "."+key)
}

// openCookieDB opens the profile's cookie store read-only, so it can be read
// while the embedded browser holds it open.
func openCookieDB(profileDir string) (*sql.DB, error) {
	path := filepath.Join(profileDir, "Default", "Network", "Cookies")
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNoProfile
		}
		return nil, err
	}
	dsn := "file:" + filepath.ToSlash(path) + "?mode=ro&_busy_timeout=4000"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// loadKey decrypts the AES key Chromium keeps in Local State. The key is
// protected with DPAPI, so another Windows user cannot read it.
func loadKey(profileDir string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(profileDir, "Local State"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNoProfile
		}
		return nil, err
	}
	var state struct {
		OSCrypt struct {
			EncryptedKey string `json:"encrypted_key"`
		} `json:"os_crypt"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("no pudimos leer el perfil del navegador: %w", err)
	}
	if state.OSCrypt.EncryptedKey == "" {
		return nil, ErrNoProfile
	}
	sealed, err := base64.StdEncoding.DecodeString(state.OSCrypt.EncryptedKey)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(sealed, []byte("DPAPI")) {
		return nil, ErrUnsupportedEncryption
	}
	return dpapiUnprotect(sealed[len("DPAPI"):])
}

// decryptValue opens one cookie: "v10"/"v11" + 12-byte nonce + ciphertext +
// tag, with the SHA-256 of the host in front of the plaintext.
func decryptValue(key []byte, hostKey string, encrypted []byte) (string, error) {
	if bytes.HasPrefix(encrypted, []byte("v20")) {
		return "", ErrUnsupportedEncryption
	}
	if len(encrypted) < 3+12+16 {
		return "", errors.New("cookie cifrada incompleta")
	}
	prefix := string(encrypted[:3])
	if prefix != "v10" && prefix != "v11" {
		return "", fmt.Errorf("formato de cookie desconocido (%q)", prefix)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, encrypted[3:15], encrypted[15:], nil)
	if err != nil {
		return "", err
	}
	return string(stripHostHash(plain, hostKey)), nil
}

// stripHostHash removes the SHA-256 of the cookie's host that Chromium writes
// in front of the value. The hash is checked against the stored host key (and
// its dotless form); if it does not match, a binary 32-byte prefix followed by
// a printable value is treated as the hash anyway, so an older value is not
// corrupted.
func stripHostHash(plain []byte, hostKey string) []byte {
	if len(plain) <= 32 {
		return plain
	}
	for _, candidate := range []string{hostKey, strings.TrimPrefix(hostKey, ".")} {
		expected := sha256.Sum256([]byte(candidate))
		if bytes.Equal(plain[:32], expected[:]) {
			return plain[32:]
		}
	}
	if !printable(plain[:32]) && printable(plain[32:]) {
		return plain[32:]
	}
	return plain
}

// printable reports whether every byte is plain ASCII text.
func printable(data []byte) bool {
	for _, b := range data {
		if b < 0x20 || b > 0x7e {
			return false
		}
	}
	return true
}

// dpapiUnprotect decrypts data sealed for the current Windows user.
func dpapiUnprotect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	in := windows.DataBlob{Size: uint32(len(data))}
	in.Data = &data[0]
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, nil, 0, nil, cryptProtectUIForbidden, &out); err != nil {
		return nil, fmt.Errorf("no pudimos descifrar la clave del navegador: %w", err)
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) //nolint:errcheck
	if out.Data == nil || out.Size == 0 {
		return nil, nil
	}
	plain := make([]byte, out.Size)
	copy(plain, unsafe.Slice(out.Data, out.Size))
	return plain, nil
}
