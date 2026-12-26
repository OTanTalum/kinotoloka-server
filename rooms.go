package main

import (
	"encoding/base64"
	"net/http"
	"regexp"
	"sync"
	"time"
)

const (
	maxRooms = 200
	// maxRoomsPerAddress не дає одній адресі зайняти всі кімнати. За однією
	// адресою може бути ціла мережа людей.
	maxRoomsPerAddress = 20
	maxFilm            = 48 << 10
	// roomAge — скільки кімната живе після останнього зв'язку з будь-ким.
	roomAge = 30 * time.Minute
	// roomCodeAge — скільки діють 6 цифр. Посилання діє, доки є кімната.
	roomCodeAge = 15 * time.Minute
	// maxHold — скільки щонайдовше тримати запит без новин.
	maxHold = 10 * time.Second
)

// roomID — хеш секрету з посилання. Самого секрету сервер не знає.
var roomID = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)

type openRoom struct {
	*room
	address   string
	code      string
	codeUntil int64
	usedAt    int64
}

// Rooms — спільні перегляди. Живуть лише в пам'яті.
type Rooms struct {
	mu    sync.Mutex
	epoch time.Time
	now   func() time.Time
	open  map[string]*openRoom
	codes map[string]string
	seen  *seenRequests
}

func newRooms(now func() time.Time) *Rooms {
	return &Rooms{epoch: now(), now: now, open: map[string]*openRoom{}, codes: map[string]string{}, seen: newSeenRequests()}
}

// clock не стрибає, коли сервер підводить годинник.
func (s *Rooms) clock() int64 { return s.now().Sub(s.epoch).Milliseconds() }

type roomRequest struct {
	ID string `json:"id"`
	// Code і Key — замість ID, коли набрано 6 цифр.
	Code string `json:"code"`
	Key  string `json:"key"`
	Name string `json:"name"`

	// Film і Position — лише для нової кімнати.
	Film     string `json:"film"`
	Position int64  `json:"positionMs"`

	// Seen — версія, яку глядач уже має: сервер тримає відповідь до Hold
	// мілісекунд, доки не з'явиться новіша.
	Seen int64 `json:"seen"`
	Hold int64 `json:"holdMs"`
	// FilmSeq — який опис фільму вже є, щоб не надсилати його щоразу.
	FilmSeq int64    `json:"filmSeq"`
	Report  *report  `json:"report"`
	Command *command `json:"command"`
	// Invite — показано запрошення, потрібні чинні 6 цифр.
	Invite bool `json:"invite"`

	// proof — підпис запиту. Однаковий він лише в повторів.
	proof string
}

type roomView struct {
	ID        string   `json:"id"`
	Version   int64    `json:"version"`
	Me        int      `json:"me"`
	Box       string   `json:"box,omitempty"`
	Film      string   `json:"film,omitempty"`
	FilmSeq   int64    `json:"filmSeq"`
	Step      int64    `json:"step"`
	Playing   bool     `json:"playing"`
	Running   bool     `json:"running"`
	Position  int64    `json:"positionMs"`
	At        int64    `json:"at"`
	Rate      float64  `json:"rate"`
	WaitSince int64    `json:"waitSince"`
	Stay      bool     `json:"stay"`
	Members   []member `json:"members"`
	Events    []event  `json:"events"`
	Code      string   `json:"code,omitempty"`
	CodeUntil int64    `json:"codeUntil,omitempty"`
	// Received і Sent — за ними застосунок звіряє свій годинник із серверним.
	Received int64 `json:"received"`
	Sent     int64 `json:"sent"`
}

func (s *Rooms) view(id string, r *openRoom, m *member, req roomRequest, received int64) roomView {
	v := roomView{
		ID: id, Version: r.Version, Me: m.ID, Box: m.box, FilmSeq: r.FilmSeq, Step: r.Step,
		Playing: r.Playing, Running: r.Running, Position: r.Position, At: r.At, Rate: r.Rate,
		WaitSince: r.WaitSince, Stay: r.Stay, Events: append([]event{}, r.Events...),
		Members: make([]member, len(r.Members)), Received: received, Sent: s.clock(),
	}
	for i, o := range r.Members {
		v.Members[i] = *o
	}
	if req.FilmSeq != r.FilmSeq {
		v.Film = r.Film
	}
	if req.Invite {
		v.Code, v.CodeUntil = r.code, r.codeUntil
	}
	return v
}

func (s *Rooms) sweep(now int64) {
	for id, r := range s.open {
		if now-r.usedAt > roomAge.Milliseconds() {
			s.close(id, r)
		}
	}
}

func (s *Rooms) close(id string, r *openRoom) {
	delete(s.codes, r.code)
	delete(s.open, id)
}

// makeRoom звільняє місце для ще однієї кімнати з цієї адреси. false — усі її
// кімнати зайняті глядачами.
func (s *Rooms) makeRoom(address string) bool {
	count, oldest := 0, ""
	for id, r := range s.open {
		if r.address != address {
			continue
		}
		count++
		if len(r.Members) == 0 && (oldest == "" || r.usedAt < s.open[oldest].usedAt) {
			oldest = id
		}
	}
	if count < maxRoomsPerAddress {
		return true
	}
	if oldest == "" {
		return false
	}
	s.close(oldest, s.open[oldest])
	return true
}

// invite лишає чинні цифри, доки їм є ще хоч п'ять хвилин.
func (s *Rooms) invite(id string, r *openRoom, now int64) error {
	if r.code != "" && r.codeUntil-now > 5*60_000 {
		return nil
	}
	code, err := shortCode(func(code string) bool { return s.codes[code] != "" })
	if err != nil {
		return err
	}
	delete(s.codes, r.code)
	r.code, r.codeUntil = code, now+roomCodeAge.Milliseconds()
	s.codes[code] = id
	return nil
}

func (s *Rooms) byCode(code string, now int64) string {
	id := s.codes[code]
	if r := s.open[id]; r != nil && now < r.codeUntil {
		return id
	}
	return ""
}

// leaveOthers: один пристрій дивиться щось одне.
func (s *Rooms) leaveOthers(c caller, stay string, now int64) {
	for id, r := range s.open {
		if m := r.find(c); m != nil && id != stay {
			r.leave(m, now)
		}
	}
}

// kick виводить пристрій, який від'єднали від акаунта. Назад його не пустить
// [Accounts.Check].
func (s *Rooms) kick(c caller) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.leaveOthers(c, "", s.clock())
}

func (s *Rooms) create(c caller, address string, req roomRequest) (any, error) {
	if !roomID.MatchString(req.ID) || req.Film == "" || len(req.Film) > maxFilm ||
		req.Name == "" || len(req.Name) > maxName || !validPosition(req.Position) {
		return nil, errRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	s.sweep(now)
	r := s.open[req.ID]
	if r != nil {
		// Повтор запиту, відповідь на який загубилася.
		if m := r.find(c); m != nil {
			return s.view(req.ID, r, m, req, now), nil
		}
		return nil, errTaken
	}
	if s.seen.repeated(req.proof, now) {
		return nil, errTaken
	}
	if !s.makeRoom(address) {
		return nil, errLimit
	}
	if len(s.open) >= maxRooms {
		return nil, errBusy
	}
	s.leaveOthers(c, req.ID, now)
	r = &openRoom{room: newRoom(req.Film, req.Position), address: address, usedAt: now}
	s.open[req.ID] = r
	m, err := r.join(c, req.Name, "", now)
	if err == nil && req.Invite {
		err = s.invite(req.ID, r, now)
	}
	if err != nil {
		return nil, err
	}
	return s.view(req.ID, r, m, req, now), nil
}

func (s *Rooms) join(c caller, req roomRequest) (any, error) {
	byCode := req.Code != ""
	key, err := base64.RawURLEncoding.DecodeString(req.Key)
	if len(req.Name) > maxName || byCode && (err != nil || len(key) != 32) || !byCode && req.Name == "" {
		return nil, errRequest
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	s.sweep(now)
	id := req.ID
	if byCode {
		id = s.byCode(req.Code, now)
		// Імені ще нема чим зашифрувати.
		req.Name = ""
	} else {
		req.Key = ""
	}
	r := s.open[id]
	if r == nil {
		return nil, errNotFound
	}
	r.tick(now)
	if s.seen.repeated(req.proof, now) {
		if m := r.find(c); m != nil {
			return s.view(id, r, m, req, now), nil
		}
		return nil, errTaken
	}
	m, err := r.join(c, req.Name, req.Key, now)
	if err != nil {
		return nil, err
	}
	s.leaveOthers(c, id, now)
	r.usedAt = now
	return s.view(id, r, m, req, now), nil
}

// sync приймає стан і дію глядача й віддає кімнату, щойно в ній є новини.
func (s *Rooms) sync(r *http.Request, c caller, req roomRequest) (any, error) {
	if req.Report != nil && !req.Report.valid() {
		return nil, errRequest
	}
	hold := min(time.Duration(max(req.Hold, 0))*time.Millisecond, maxHold)
	timer := time.NewTimer(hold)
	defer timer.Stop()

	s.mu.Lock()
	defer s.mu.Unlock()
	received := s.clock()
	first, last := true, hold == 0
	for {
		now := s.clock()
		o := s.open[req.ID]
		if o == nil {
			return nil, errNotFound
		}
		m := o.find(c)
		if m == nil {
			return nil, errNotFound
		}
		if first {
			first = false
			if s.seen.repeated(req.proof, now) {
				// Свій повтор дістане відповідь, а чужий нічого не змінить.
				req.Invite = false
				continue
			}
			o.usedAt = now
			o.hear(m, now)
			if req.Report != nil {
				o.accept(m, *req.Report, now)
			}
			if req.Command != nil {
				if err := o.do(m, *req.Command, now); err != nil {
					return nil, err
				}
				if req.Command.Kind == "leave" {
					return empty, nil
				}
			}
			if req.Invite {
				if err := s.invite(req.ID, o, now); err != nil {
					return nil, err
				}
			}
		}
		o.tick(now)
		if last || o.Version > req.Seen {
			return s.view(req.ID, o, m, req, received), nil
		}
		changed := o.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-timer.C:
			last = true
		case <-r.Context().Done():
			last = true
		}
		s.mu.Lock()
	}
}

func (s *Server) registerRooms(mux *http.ServeMux) {
	mux.HandleFunc("GET /watch", page("static/watch.html"))

	handle := func(do func(r *http.Request, c caller, req roomRequest) (any, error)) http.HandlerFunc {
		return s.signed(func(r *http.Request, c caller, body []byte) (any, error) {
			req, err := parse[roomRequest](body)
			if err != nil {
				return nil, err
			}
			req.proof = r.Header.Get("X-Signature")
			return do(r, c, req)
		})
	}
	mux.HandleFunc("POST /v2/rooms/create", handle(func(r *http.Request, c caller, req roomRequest) (any, error) {
		if err := s.accounts.Check(c.account, c.device); err != nil {
			return nil, err
		}
		address := clientAddress(r)
		if !s.codes.Allow(address, s.now()) {
			return nil, errLimit
		}
		return s.rooms.create(c, address, req)
	}))
	mux.HandleFunc("POST /v2/rooms/join", handle(func(r *http.Request, c caller, req roomRequest) (any, error) {
		if err := s.accounts.Check(c.account, c.device); err != nil {
			return nil, err
		}
		if req.Code != "" && (!s.guesses.Allow(clientAddress(r), s.now()) || !s.allGuesses.Allow("", s.now())) {
			return nil, errLimit
		}
		return s.rooms.join(c, req)
	}))
	mux.HandleFunc("POST /v2/rooms/sync", handle(func(r *http.Request, c caller, req roomRequest) (any, error) {
		return s.rooms.sync(r, c, req)
	}))
}
