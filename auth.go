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
	errSignature = apiError{http.StatusUnauthorized, "wrong signature"}
	errRemoved   = apiError{http.StatusForbidden, "device is removed"}
	errNotFound  = apiError{http.StatusNotFound, "not found"}
	errClock     = apiError{http.StatusConflict, "clocks differ"}
	errTaken     = apiError{http.StatusGone, "already used"}
	errLimit     = apiError{http.StatusTooManyRequests, "too many attempts"}
	errBusy      = apiError{http.StatusServiceUnavailable, "server is full"}
)

func writeError(w http.ResponseWriter, err error) {
	var known apiError
	if !errors.As(err, &known) {
		logf("Помилка: %v", err)
		known = apiError{http.StatusInternalServerError, "server error"}
	}
	http.Error(w, known.text, known.status)
}

// authenticate перевіряє підпис запиту. account — відкритий ключ Ed25519 у
// base64url, він же номер акаунта; device — 16 випадкових байтів у hex.
//
// Чи не від'єднано пристрій, перевіряє [Accounts].
func authenticate(r *http.Request, body []byte, now time.Time) (account, device string, err error) {
	account = r.Header.Get("X-Account")
	device = r.Header.Get("X-Device")
	at := r.Header.Get("X-Time")
	key, err := base64.RawURLEncoding.Strict().DecodeString(account)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return "", "", errSignature
	}
	if id, err := hex.DecodeString(device); err != nil || len(id) != 16 || strings.ToLower(device) != device {
		return "", "", errSignature
	}
	signature, err := base64.RawURLEncoding.DecodeString(r.Header.Get("X-Signature"))
	if err != nil || !ed25519.Verify(key, signedText(r.Method, r.URL.Path, account, device, at, body), signature) {
		return "", "", errSignature
	}
	seconds, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return "", "", errSignature
	}
	if now.Sub(time.Unix(seconds, 0)).Abs() > maxClockSkew {
		return "", "", errClock
	}
	return account, device, nil
}

func signedText(method, path, account, device, at string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(strings.Join([]string{
		"kinotoloka-2", method, path, account, device, at, hex.EncodeToString(sum[:]),
	}, "\n"))
}
