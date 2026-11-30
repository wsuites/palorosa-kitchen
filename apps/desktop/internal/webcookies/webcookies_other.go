//go:build !windows

// Package webcookies reads the cookies of the embedded browser profile. The
// desktop app ships on Windows; other platforms only need the API to compile.
package webcookies

import (
	"context"
	"errors"
	"time"
)

// Cookie is one stored cookie.
type Cookie struct {
	Host    string
	Name    string
	Value   string
	Expires time.Time
}

// ErrNoProfile means the embedded browser has not stored anything yet.
var ErrNoProfile = errors.New("el navegador interno todavía no guardó cookies")

// ErrUnsupportedEncryption means the profile uses an encryption this app
// cannot read.
var ErrUnsupportedEncryption = errors.New("el navegador guarda las cookies con un cifrado que la app no puede leer")

// ProfileDir is where the embedded browser keeps its profile.
func ProfileDir() (string, error) {
	return "", errors.New("solo disponible en Windows")
}

// Read returns the cookies stored for host.
func Read(context.Context, string, string) ([]Cookie, error) {
	return nil, errors.New("solo disponible en Windows")
}

// Header renders the cookies as a "Cookie:" header value.
func Header(cookies []Cookie) string {
	return ""
}

// LoggedIn returns the value of the WordPress "wordpress_logged_in_*" cookie.
func LoggedIn([]Cookie) string {
	return ""
}
