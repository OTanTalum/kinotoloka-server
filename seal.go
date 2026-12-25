package main

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
)

const (
	codeLength = 20
	nonceSize  = 12
	// maxPlain — межа розпакованого повідомлення.
	maxPlain = 64 << 20
)

// Box шифрує повідомлення ключем із коду. Код у мережу не надсилається, тому
// обмін безпечний і без HTTPS: стороння людина його не прочитає й не підробить.
//
// Повідомлення: nonce (12 байтів), далі AES-256-GCM від gzip від JSON.
// Додаткові дані прив'язують відповідь до її запиту.
type Box struct{ aead cipher.AEAD }

func newBox(code string) (Box, error) {
	key := sha256.Sum256([]byte("kinotoloka-sync-1:" + code))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return Box{}, err
	}
	aead, err := cipher.NewGCM(block)
	return Box{aead}, err
}

var requestData = []byte("request")

func responseData(request []byte) []byte {
	return append([]byte("response"), request[:nonceSize]...)
}

func (b Box) seal(plain, data []byte) ([]byte, error) {
	var packed bytes.Buffer
	w := gzip.NewWriter(&packed)
	_, err := w.Write(plain)
	if err = errors.Join(err, w.Close()); err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return b.aead.Seal(nonce, nonce, packed.Bytes(), data), nil
}

func (b Box) open(message, data []byte) ([]byte, error) {
	if len(message) < nonceSize {
		return nil, errors.New("message is too short")
	}
	packed, err := b.aead.Open(nil, message[:nonceSize], message[nonceSize:], data)
	if err != nil {
		return nil, err
	}
	r, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, err
	}
	plain, err := io.ReadAll(io.LimitReader(r, maxPlain+1))
	if err == nil && len(plain) > maxPlain {
		err = errors.New("message is too long")
	}
	return plain, err
}
