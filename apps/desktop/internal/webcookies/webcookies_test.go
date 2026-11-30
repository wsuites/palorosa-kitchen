//go:build windows

package webcookies

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/sys/windows"
)

// profile writes a WebView2-like profile (a DPAPI-protected key in Local State
// and an empty cookie database) and returns its folder and key.
func profile(t *testing.T) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	state, err := json.Marshal(map[string]any{
		"os_crypt": map[string]string{
			"encrypted_key": base64.StdEncoding.EncodeToString(append([]byte("DPAPI"), protect(t, key)...)),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Local State"), state, 0o600); err != nil {
		t.Fatal(err)
	}
	network := filepath.Join(dir, "Default", "Network")
	if err := os.MkdirAll(network, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(network, "Cookies"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE cookies (host_key TEXT, name TEXT, value TEXT, encrypted_value BLOB, expires_utc INTEGER)`); err != nil {
		t.Fatal(err)
	}
	return dir, key
}

// seedProfile adds a WordPress session for the store, a helper cookie on the
// parent domain, a cookie for an unrelated host and an expired one.
func seedProfile(t *testing.T) string {
	t.Helper()
	dir, key := profile(t)
	insert(t, dir,
		[]any{"palorosabreakfast.com", "wordpress_logged_in_abc", "", encrypt(t, key, "palorosabreakfast.com", "ana%7C1"), webkitMicros(time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC))},
		[]any{".palorosabreakfast.com", "wp-settings-1", "", encrypt(t, key, "palorosabreakfast.com", "muted=1"), 0},
		[]any{"palorosabreakfast.com", "vieja", "", encrypt(t, key, "palorosabreakfast.com", "x"), webkitMicros(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))},
		[]any{"otro.example", "palorosa_session", "plain-token", nil, 0},
	)
	return dir
}

// webkitMicros mirrors the timestamp Chromium stores (microseconds since 1601).
func webkitMicros(when time.Time) int64 {
	return when.Unix()*1_000_000 + 11644473600000000
}

func insert(t *testing.T, dir string, rows ...[]any) {
	t.Helper()
	db, err := sql.Open("sqlite3", filepath.Join(dir, "Default", "Network", "Cookies"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, row := range rows {
		if _, err := db.Exec(`INSERT INTO cookies (host_key, name, value, encrypted_value, expires_utc) VALUES (?, ?, ?, ?, ?)`, row...); err != nil {
			t.Fatal(err)
		}
	}
}

func protect(t *testing.T, data []byte) []byte {
	t.Helper()
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, nil, 0, nil, cryptProtectUIForbidden, &out); err != nil {
		t.Fatal(err)
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data))) //nolint:errcheck
	return append([]byte(nil), unsafe.Slice(out.Data, out.Size)...)
}

func encrypt(t *testing.T, key []byte, host, value string) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(host))
	plain := append(hash[:], []byte(value)...)
	sealed := gcm.Seal(nil, nonce, plain, nil)
	return append(append([]byte("v10"), nonce...), sealed...)
}

func TestReadProfileCookies(t *testing.T) {
	dir := seedProfile(t)
	cookies, err := Read(context.Background(), dir, "palorosabreakfast.com")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"wordpress_logged_in_abc": "ana%7C1",
		"wp-settings-1":           "muted=1",
	}
	if len(cookies) != len(want) {
		t.Fatalf("cookies = %+v", cookies)
	}
	for _, cookie := range cookies {
		if want[cookie.Name] != cookie.Value {
			t.Fatalf("%s = %q, want %q", cookie.Name, cookie.Value, want[cookie.Name])
		}
	}
	if login := LoggedIn(cookies); login != "ana%7C1" {
		t.Fatalf("LoggedIn = %q", login)
	}
	if header := Header(cookies); header != "wordpress_logged_in_abc=ana%7C1; wp-settings-1=muted=1" {
		t.Fatalf("Header = %q", header)
	}
}

// TestReadFiltersOtherHosts makes sure the app never picks up a cookie from
// another site (the panel's own session, for example).
func TestReadFiltersOtherHosts(t *testing.T) {
	dir := seedProfile(t)
	cookies, err := Read(context.Background(), dir, "www.palorosabreakfast.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range cookies {
		if cookie.Name == "palorosa_session" {
			t.Fatal("a cookie from another host leaked in")
		}
	}
}

// TestReadUnsupportedEncryption reports Chromium's app-bound v20 scheme so the
// panel can fall back to the manual paste.
func TestReadUnsupportedEncryption(t *testing.T) {
	dir, _ := profile(t)
	insert(t, dir,
		[]any{"tienda.example", "wordpress_logged_in_x", "", append([]byte("v20"), make([]byte, 40)...), 0},
	)
	if _, err := Read(context.Background(), dir, "tienda.example"); !errors.Is(err, ErrUnsupportedEncryption) {
		t.Fatalf("err = %v, want ErrUnsupportedEncryption", err)
	}
}
