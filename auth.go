package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// apiError — відповідь, яку розуміє застосунок.
type apiError struct {
	status int
	text   string
}

func (e apiError) Error() string { return e.text }

var (
	errRequest   = apiError{http.StatusBadRequest, "wrong request"}
	errTooLarge  = apiError{http.StatusRequestEntityTooLarge, "too large"}
	errSignature = apiError{http.StatusUnauthorized, "wrong signature"}
	errNotFound  = apiError{http.StatusNotFound, "not found"}
	errClock     = apiError{http.StatusConflict, "clocks differ"}
	errTaken     = apiError{http.StatusGone, "already used"}
	errLimit     = apiError{http.StatusTooManyRequests, "too many attempts"}
	errBusy      = apiError{http.StatusServiceUnavailable, "server is full"}
)

// removedError — пристрій від'єднано. Текст відповіді — позначка, запечатана
// ключем акаунта: без неї застосунок не повірить, бо 403 може надіслати й роутер.
func removedError(mark string) error { return apiError{http.StatusForbidden, mark} }

func writeError(w http.ResponseWriter, err error) {
	var known apiError
	if !errors.As(err, &known) {
		logf("Помилка: %v", err)
		known = apiError{http.StatusInternalServerError, "server error"}
	}
	http.Error(w, known.text, known.status)
}

// credentials — заголовки підписаного запиту.
type credentials struct {
	account, device, at string
	key, signature      []byte
}

// readCredentials перевіряє все, що можна, ще до читання тіла. account —
// відкритий ключ Ed25519 у base64url, він же номер акаунта; device —
// 16 випадкових байтів у hex.
func readCredentials(r *http.Request, now time.Time) (credentials, error) {
	c := credentials{
		account: r.Header.Get("X-Account"),
		device:  r.Header.Get("X-Device"),
		at:      r.Header.Get("X-Time"),
	}
	var err error
	if c.key, err = base64.RawURLEncoding.Strict().DecodeString(c.account); err != nil || len(c.key) != ed25519.PublicKeySize {
		return c, errSignature
	}
	if id, err := hex.DecodeString(c.device); err != nil || len(id) != 16 || strings.ToLower(c.device) != c.device {
		return c, errSignature
	}
	// Strict: одному підпису має відповідати один запис, див. seenRequests.
	if c.signature, err = base64.RawURLEncoding.Strict().DecodeString(r.Header.Get("X-Signature")); err != nil || len(c.signature) != ed25519.SignatureSize {
		return c, errSignature
	}
	seconds, err := strconv.ParseInt(c.at, 10, 64)
	if err != nil {
		return c, errSignature
	}
	if now.Sub(time.Unix(seconds, 0)).Abs() > maxClockSkew {
		return c, errClock
	}
	return c, nil
}

// verify перевіряє підпис. Чи не від'єднано пристрій, перевіряє [Accounts].
func (c credentials) verify(r *http.Request, body []byte) error {
	if !ed25519.Verify(c.key, signedText(r.Method, r.URL.Path, c.account, c.device, c.at, body), c.signature) {
		return errSignature
	}
	return nil
}

func signedText(method, path, account, device, at string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(strings.Join([]string{
		"kinotoloka-2", method, path, account, device, at, hex.EncodeToString(sum[:]),
	}, "\n"))
}
