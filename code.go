package main

import (
	"crypto/rand"
	"fmt"
	"math/big"
)

// shortCode — 6 випадкових цифр, яких ще немає серед чинних кодів.
func shortCode(taken func(string) bool) (string, error) {
	for range 100 {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		if err != nil {
			return "", err
		}
		if code := fmt.Sprintf("%06d", n); !taken(code) {
			return code, nil
		}
	}
	return "", errBusy
}
