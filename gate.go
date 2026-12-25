package main

import (
	"io"
	"net/http"
	"sync"
)

const (
	// maxBody — межа для обміну історією, maxSmallBody — для решти запитів.
	maxBody      = 8 << 20
	maxSmallBody = 128 << 10

	// Скільки байтів тіл можна тримати в пам'яті одночасно: разом і для
	// однієї адреси. Без цього домашній сервер поклали б запити без підпису.
	maxBodies          = 64 << 20
	maxBodiesOfAddress = 16 << 20
)

// Gate рахує байти запитів, які зараз обробляються.
type Gate struct {
	mu        sync.Mutex
	total     int64
	addresses map[string]int64
}

func newGate() *Gate { return &Gate{addresses: map[string]int64{}} }

func (g *Gate) enter(address string, size int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.total+size > maxBodies || g.addresses[address]+size > maxBodiesOfAddress {
		return false
	}
	g.total += size
	g.addresses[address] += size
	return true
}

func (g *Gate) leave(address string, size int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.total -= size
	if g.addresses[address] -= size; g.addresses[address] <= 0 {
		delete(g.addresses, address)
	}
}

// read читає тіло, не довше за limit. Місце для нього займається ще до
// читання; done його звільняє.
func (g *Gate) read(w http.ResponseWriter, r *http.Request, limit int64) (body []byte, done func(), err error) {
	size := r.ContentLength
	if size > limit {
		return nil, nil, errTooLarge
	}
	if size < 0 {
		size = limit
	}
	address := clientAddress(r)
	if !g.enter(address, size) {
		return nil, nil, errBusy
	}
	done = func() { g.leave(address, size) }
	body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		done()
		return nil, nil, errRequest
	}
	return body, done, nil
}
