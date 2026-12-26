package main

import (
	"embed"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"time"
)

//go:embed static
var static embed.FS

// Server — усе, що потрібно маршрутам /v2.
type Server struct {
	now      func() time.Time
	accounts *Accounts
	pairings *Pairings
	rooms    *Rooms
	// history і small рахують тіла запитів окремо: обмін історією не має
	// заважати кімнатам.
	history *Gate
	small   *Gate

	// newAccounts, codes і guesses рахують спроби з однієї адреси.
	newAccounts *Limiter
	codes       *Limiter
	guesses     *Limiter
	// allGuesses — спроби вгадати код з усіх адрес разом.
	allGuesses *Limiter
}

func newServer(accounts *Accounts, now func() time.Time) *Server {
	return &Server{
		now:         now,
		accounts:    accounts,
		pairings:    newPairings(),
		rooms:       newRooms(now),
		history:     newGate(maxBody, maxBodies, maxBodiesOfAddress, 0),
		small:       newGate(maxSmallBody, maxSmallBodies, maxSmallBodiesOfAddress, smallBodyTime),
		newAccounts: newLimiter(10, time.Hour),
		codes:       newLimiter(30, 10*time.Minute),
		guesses:     newLimiter(20, 10*time.Minute),
		allGuesses:  newLimiter(1000, 10*time.Minute),
	}
}

// caller — хто надіслав підписаний запит.
type caller struct{ account, device string }

type signedHandler func(r *http.Request, c caller, body []byte) (any, error)

// signed перевіряє підпис невеликого запиту й відповідає JSON.
func (s *Server) signed(handle signedHandler) http.HandlerFunc {
	return s.signedBy(s.small, handle)
}

func (s *Server) signedBy(gate *Gate, handle signedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := readCredentials(r, s.now())
		if err != nil {
			writeError(w, err)
			return
		}
		s.reply(w, r, gate, func(body []byte) (any, error) {
			if err := c.verify(r, body); err != nil {
				return nil, err
			}
			return handle(r, caller{c.account, c.device}, body)
		})
	}
}

func (s *Server) reply(w http.ResponseWriter, r *http.Request, gate *Gate, handle func(body []byte) (any, error)) {
	body, done, err := gate.read(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	defer done()
	value, err := handle(body)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(value)
}

func parse[T any](body []byte) (T, error) {
	var value T
	if json.Unmarshal(body, &value) != nil {
		return value, errRequest
	}
	return value, nil
}

var empty = struct{}{}

func (s *Server) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /pair", page("static/open.html"))

	mux.HandleFunc("POST /v2/sync", s.signedBy(s.history, func(r *http.Request, c caller, body []byte) (any, error) {
		req, err := parse[recordsRequest](body)
		if err != nil {
			return nil, err
		}
		now := s.now()
		return s.accounts.Sync(c.account, c.device, req, now.Unix(), func() bool {
			return s.newAccounts.Allow(clientAddress(r), now)
		})
	}))
	mux.HandleFunc("GET /v2/devices", s.signed(func(_ *http.Request, c caller, _ []byte) (any, error) {
		devices, err := s.accounts.Devices(c.account, c.device)
		return map[string]any{"devices": devices}, err
	}))
	mux.HandleFunc("DELETE /v2/devices/{id}", s.signed(func(r *http.Request, c caller, body []byte) (any, error) {
		req, err := parse[struct{ Mark string }](body)
		if err != nil || req.Mark == "" || len(req.Mark) > maxName {
			return nil, errRequest
		}
		target := r.PathValue("id")
		if err := s.accounts.Remove(c.account, c.device, target, req.Mark, s.now()); err != nil {
			return nil, err
		}
		s.rooms.kick(caller{c.account, target})
		return empty, nil
	}))
	s.registerPairing(mux)
	s.registerRooms(mux)
}

func (s *Server) registerPairing(mux *http.ServeMux) {
	// Старий пристрій.
	mux.HandleFunc("POST /v2/pairing", s.signed(func(r *http.Request, c caller, _ []byte) (any, error) {
		if err := s.accounts.Check(c.account, c.device); err != nil {
			return nil, err
		}
		if !s.codes.Allow(clientAddress(r), s.now()) {
			return nil, errLimit
		}
		code, err := s.pairings.Create(c.account, s.now())
		return map[string]any{"code": code, "seconds": int(pairingAge / time.Second)}, err
	}))
	mux.HandleFunc("GET /v2/pairing/{code}", s.signed(func(r *http.Request, c caller, _ []byte) (any, error) {
		claim, err := s.pairings.Claimed(r.PathValue("code"), c.account, s.now())
		return map[string]any{"claim": claim}, err
	}))
	mux.HandleFunc("DELETE /v2/pairing/{code}", s.signed(func(r *http.Request, c caller, _ []byte) (any, error) {
		s.pairings.Cancel(r.PathValue("code"), c.account, s.now())
		return empty, nil
	}))
	mux.HandleFunc("POST /v2/pairing/{code}/answer", s.signed(func(r *http.Request, c caller, body []byte) (any, error) {
		req, err := parse[struct{ PublicKey, Answer string }](body)
		if err != nil || len(req.Answer) > maxAnswer {
			return nil, errRequest
		}
		if err := s.accounts.Check(c.account, c.device); err != nil {
			return nil, err
		}
		return empty, s.pairings.Answer(r.PathValue("code"), c.account, req.PublicKey, req.Answer, s.now())
	}))

	// Новий пристрій: ключа акаунта в нього ще немає, тож і підпису теж.
	mux.HandleFunc("POST /v2/pairing/{code}/claim", func(w http.ResponseWriter, r *http.Request) {
		s.reply(w, r, s.small, func(body []byte) (any, error) {
			now := s.now()
			if !s.guesses.Allow(clientAddress(r), now) || !s.allGuesses.Allow("", now) {
				return nil, errLimit
			}
			claim, err := parse[Claim](body)
			key, keyErr := base64.RawURLEncoding.DecodeString(claim.PublicKey)
			if err != nil || keyErr != nil || len(key) != 32 || claim.Name == "" || len(claim.Name) > 200 {
				return nil, errRequest
			}
			return empty, s.pairings.Claim(r.PathValue("code"), claim, now)
		})
	})
	mux.HandleFunc("GET /v2/pairing/{code}/answer", func(w http.ResponseWriter, r *http.Request) {
		s.reply(w, r, s.small, func([]byte) (any, error) {
			answer, err := s.pairings.Result(r.PathValue("code"), r.URL.Query().Get("key"), s.now())
			return map[string]any{"answer": answer}, err
		})
	})
}

var pageName = regexp.MustCompile(`^static/[a-z]+\.html$`)

// page віддає вбудовану сторінку.
func page(name string) http.HandlerFunc {
	if !pageName.MatchString(name) {
		panic(name)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.ServeFileFS(w, r, static, name)
	}
}
