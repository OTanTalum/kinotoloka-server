package main

import (
	"io"
	"net/http"
	"sync"
	"time"
)

const (
	// maxBody — межа для обміну історією, maxSmallBody — для решти запитів.
	maxBody      = 8 << 20
	maxSmallBody = 128 << 10

	// Скільки байтів тіл можна тримати в пам'яті одночасно: разом і для
	// однієї адреси. Без цього домашній сервер поклали б запити без підпису.
	maxBodies               = 64 << 20
	maxBodiesOfAddress      = 16 << 20
	maxSmallBodies          = 16 << 20
	maxSmallBodiesOfAddress = 1 << 20

	// smallBodyTime — за скільки має надійти мале тіло.
	smallBodyTime = 20 * time.Second

	// firstPart — скільки місця тіло займає, доки з нього нічого не надійшло.
	firstPart = 4 << 10
)

// Gate рахує байти запитів, які зараз обробляються.
type Gate struct {
	body, max, maxOfAddress int64
	// time — за скільки має надійти тіло; 0 — досить межі самого сервера.
	time time.Duration

	mu        sync.Mutex
	total     int64
	addresses map[string]int64
}

func newGate(body, max, maxOfAddress int64, time time.Duration) *Gate {
	return &Gate{body: body, max: max, maxOfAddress: maxOfAddress, time: time, addresses: map[string]int64{}}
}

func (g *Gate) enter(address string, size int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.total+size > g.max || g.addresses[address]+size > g.maxOfAddress {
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

// read читає тіло. Місце для нього займається поступово, удвічі більше за
// вже отримане: інакше сервер зайняли б з'єднання, які лише обіцяють багато
// надіслати. done звільняє місце.
func (g *Gate) read(w http.ResponseWriter, r *http.Request) (body []byte, done func(), err error) {
	// Невідомо довге тіло може мати на байт більше за межу: так видно, що
	// воно завелике.
	limit := g.body + 1
	if r.ContentLength > g.body {
		return nil, nil, errTooLarge
	}
	if r.ContentLength >= 0 {
		limit = r.ContentLength
	}
	if g.time > 0 {
		// Помилка означає лише, що з'єднання не вміє рахувати час.
		control := http.NewResponseController(w)
		control.SetReadDeadline(time.Now().Add(g.time))
		defer func() {
			// Далі відповідь може чекати на новини в кімнаті. Після збою межа
			// лишається, щоб сервер не чекав на решту тіла.
			if err == nil {
				control.SetReadDeadline(time.Time{})
			}
		}()
	}
	address := clientAddress(r)
	var taken int64
	done = func() { g.leave(address, taken) }
	for int64(len(body)) < limit {
		part := min(max(int64(len(body)), firstPart), limit-int64(len(body)))
		if !g.enter(address, part) {
			done()
			return nil, nil, errBusy
		}
		taken += part
		grown := make([]byte, int64(len(body))+part)
		have := copy(grown, body)
		n, err := io.ReadFull(r.Body, grown[have:])
		body = grown[:have+n]
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			done()
			return nil, nil, errRequest
		}
	}
	if int64(len(body)) > g.body {
		done()
		return nil, nil, errTooLarge
	}
	return body, done, nil
}
