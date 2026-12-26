package main

import (
	"math"
	"slices"
)

// Час кімнати — мілісекунди за годинником сервера.
const (
	// startLead — за скільки до старту всі дізнаються про нього, щоб
	// рушити одночасно.
	startLead = 500
	// lostAfter — стільки тиші означає, що зв'язку з глядачем немає.
	lostAfter = 8_000
	// goneAfter — після стількох тиші глядача в кімнаті більше немає.
	goneAfter = 2 * 60_000
	// outage — коли зв'язок зник у всіх одразу, а вернувся не пізніше, фільм
	// іде далі: найпевніше, перезапустився роутер, а відео в усіх грало.
	outage = 5 * 60_000
	// maxRollback — на скільки щонайбільше повертатися до того, хто відстав.
	maxRollback = 10_000

	maxMembers = 10
	maxEvents  = 10
)

const (
	stateReady = "ready"
	// Решта станів — причини, чому глядач не може дивитися просто зараз.
	stateLoading = "loading"
	stateStalled = "stalled"
	stateAway    = "away"
	stateProblem = "problem"
)

var memberStates = []string{stateReady, stateLoading, stateStalled, stateAway, stateProblem}

// member — глядач на одному пристрої. Name зашифровано ключем кімнати.
type member struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	State    string `json:"state"`
	Progress int    `json:"progress"`
	// Ready — стоїть на поточному місці й може грати.
	Ready bool `json:"ready"`
	// Awaited — без нього решта не починає. Той, хто прийшов посеред
	// фільму або кого не стали чекати, спершу сам наздоганяє решту.
	Awaited bool `json:"awaited"`
	Lost    bool `json:"lost"`
	// Key — ключ X25519 того, хто прийшов за 6 цифрами й ще не має ключа
	// кімнати. Його надсилає хтось із присутніх, запечатавши цим ключем.
	Key string `json:"key,omitempty"`

	caller   caller
	box      string
	step     int64
	position int64
	seenAt   int64
}

// event — те, про що глядачам кажуть словами. Name лишається тут, бо сам
// глядач міг уже піти.
type event struct {
	Seq      int64  `json:"seq"`
	Kind     string `json:"kind"`
	Member   int    `json:"member"`
	Name     string `json:"name"`
	Position int64  `json:"positionMs"`
}

// room — спільний перегляд: що грає, з якої хвилини і хто дивиться.
//
// Playing — чого хочуть глядачі, Running — чи відео справді йде. Коли
// перше є, а другого немає, усі чекають, доки кожен з Awaited буде готовий.
type room struct {
	Version int64
	// Film — зашифрований опис роздачі й файлу, FilmSeq — його номер.
	Film    string
	FilmSeq int64
	// Step змінюється, коли всім треба стати на нове точне місце.
	Step    int64
	Playing bool
	Running bool
	// Position — місце у відео в мить At. Доки Running, воно рухається.
	Position int64
	At       int64
	Rate     float64
	// WaitSince — відколи всі чекають.
	WaitSince int64
	// Stay — наступної серії не вмикати.
	Stay    bool
	Members []*member
	Events  []event

	lastID    int
	lastEvent int64
	changed   chan struct{}
}

func newRoom(film string, position int64) *room {
	return &room{Version: 1, Film: film, FilmSeq: 1, Step: 1, Position: position, Rate: 1, changed: make(chan struct{})}
}

// touch повідомляє всіх, хто чекає на зміни.
func (r *room) touch() {
	r.Version++
	close(r.changed)
	r.changed = make(chan struct{})
}

func (r *room) timeline(now int64) int64 {
	if !r.Running || now <= r.At {
		return r.Position
	}
	return r.Position + int64(float64(now-r.At)*r.Rate)
}

func (r *room) say(kind string, m *member, position int64) {
	r.lastEvent++
	r.Events = append(r.Events, event{r.lastEvent, kind, m.ID, m.Name, position})
	r.Events = r.Events[max(0, len(r.Events)-maxEvents):]
	r.touch()
}

func (r *room) find(c caller) *member {
	i := slices.IndexFunc(r.Members, func(m *member) bool { return m.caller == c })
	if i < 0 {
		return nil
	}
	return r.Members[i]
}

func (r *room) join(c caller, name, key string, now int64) (*member, error) {
	if m := r.find(c); m != nil {
		// Застосунок запустили знову.
		m.State, m.step, m.box = stateLoading, 0, ""
		m.Key = key
		if name != "" {
			m.Name = name
		}
		r.hear(m, now)
		r.touch()
		r.settle(now)
		return m, nil
	}
	if len(r.Members) >= maxMembers {
		return nil, errTaken
	}
	r.lastID++
	m := &member{ID: r.lastID, Name: name, State: stateLoading, Key: key, Awaited: !r.Running, caller: c, seenAt: now}
	r.Members = append(r.Members, m)
	// Без імені сказати нема про кого: воно з'явиться разом із ключем.
	if name != "" {
		r.say("join", m, r.timeline(now))
	}
	r.touch()
	return m, nil
}

func (r *room) hear(m *member, now int64) {
	m.seenAt = now
	if m.Lost {
		m.Lost = false
		r.say("back", m, r.timeline(now))
	}
}

// tick помічає тих, від кого давно нічого не чути. Окремого таймера не
// треба: поки в кімнаті хтось є, його запити приходять щокілька секунд.
func (r *room) tick(now int64) {
	var seenAt int64
	for _, m := range r.Members {
		seenAt = max(seenAt, m.seenAt)
	}
	for _, m := range slices.Clone(r.Members) {
		silence := now - m.seenAt
		if silence > goneAfter {
			// Поки чекали саме на нього, решта могла відійти. Фільм не має
			// раптом ввімкнутися сам.
			if r.Playing && !r.Running && m.Awaited {
				r.Playing = false
			}
			r.remove(m, "gone", now)
		} else if silence > lostAfter && !m.Lost {
			m.Lost = true
			// Без зв'язку з сервером відео в нього може грати далі, тож
			// решту не зупиняємо.
			if r.Running {
				m.Awaited = false
			}
			r.say("lost", m, r.timeline(now))
		}
	}
	if len(r.Members) == 0 && now-seenAt > outage {
		r.stop(r.timeline(seenAt), now)
	}
	r.settle(now)
}

func (r *room) remove(m *member, kind string, now int64) {
	r.Members = slices.DeleteFunc(r.Members, func(o *member) bool { return o == m })
	r.say(kind, m, r.timeline(now))
	r.settle(now)
}

// leave — глядач вийшов сам. Без останнього фільм стає на паузу, інакше той,
// хто повернеться за посиланням, пропустив би все, поки кімната була порожня.
func (r *room) leave(m *member, now int64) {
	position := r.timeline(now)
	r.remove(m, "leave", now)
	if len(r.Members) == 0 {
		r.stop(position, now)
	}
}

func (r *room) stop(position, now int64) {
	r.Playing = false
	if r.Running {
		r.moveTo(position, now)
	}
}

// report — що глядач каже про себе. Step — місце, на яке він уже став.
type report struct {
	Step     int64  `json:"step"`
	State    string `json:"state"`
	Position int64  `json:"positionMs"`
	Progress int    `json:"progress"`
}

func (p report) valid() bool {
	return slices.Contains(memberStates, p.State) && validPosition(p.Position) && p.Progress >= 0 && p.Progress <= 100
}

func validPosition(ms int64) bool { return ms >= 0 && ms < 100*3600_000 }

func (r *room) accept(m *member, p report, now int64) {
	// Поступ змінюється щосекунди, решті досить бачити його грубо.
	changed := m.State != p.State || m.step != p.Step || abs(m.Progress-p.Progress) >= 5
	m.State, m.step, m.position = p.State, p.Step, p.Position
	if changed {
		m.Progress = p.Progress
		r.touch()
	}
	r.settle(now)
}

func abs(x int) int { return max(x, -x) }

// settle зупиняє фільм, якщо хтось із тих, на кого чекають, відстав,
// і пускає далі, коли готові всі.
func (r *room) settle(now int64) {
	awaited := false
	for _, m := range r.Members {
		ready := m.State == stateReady && m.step == r.Step && !m.Lost
		if ready != m.Ready || ready && !m.Awaited {
			m.Ready = ready
			m.Awaited = m.Awaited || ready
			r.touch()
		}
		awaited = awaited || m.Awaited
	}
	if !awaited {
		// Усі, хто тримав фільм, пішли. Тепер він іде за тими, хто лишився.
		for _, m := range r.Members {
			if !m.Lost {
				m.Awaited = true
				awaited = true
			}
		}
	}
	if !awaited || !r.Playing {
		return
	}
	late := slices.IndexFunc(r.Members, func(m *member) bool { return m.Awaited && !m.Ready })
	switch {
	case r.Running && late >= 0:
		r.wait(now)
	case !r.Running && late < 0:
		r.Running = true
		r.At = now + startLead
		r.touch()
	}
}

// wait спиняє фільм там, де став найповільніший: ніхто нічого не пропустить.
func (r *room) wait(now int64) {
	position := r.timeline(now)
	stop := position
	for _, m := range r.Members {
		if m.Awaited && !m.Ready && m.step == r.Step && m.position >= position-maxRollback {
			stop = min(stop, m.position)
		}
	}
	r.moveTo(stop, now)
}

// moveTo ставить усіх на нове місце. Далі фільм піде, коли всі там будуть.
func (r *room) moveTo(position, now int64) {
	r.Position = position
	r.Running = false
	r.WaitSince = now
	r.Step++
	for _, m := range r.Members {
		m.Ready = false
	}
	r.touch()
}

// command — дія глядача.
type command struct {
	Kind     string  `json:"kind"`
	Position int64   `json:"positionMs"`
	Rate     float64 `json:"rate"`
	// FilmSeq — який фільм був у глядача. Коли серія закінчується, наступну
	// просять усі відразу, а ввімкнутися вона має раз.
	FilmSeq int64  `json:"filmSeq"`
	Film    string `json:"film"`
	Name    string `json:"name"`
	// Member і Box — кому й що передати.
	Member int    `json:"member"`
	Box    string `json:"box"`
}

func (r *room) do(m *member, c command, now int64) error {
	if !validPosition(c.Position) {
		return errRequest
	}
	switch c.Kind {
	case "play":
		if r.Playing {
			return nil
		}
		r.Playing = true
		r.WaitSince = now
		for _, o := range r.Members {
			o.Awaited = o.Awaited && !o.Lost
		}
		r.say("play", m, r.Position)
	case "pause":
		if !r.Playing {
			return nil
		}
		position := r.timeline(now)
		r.Playing = false
		if r.Running {
			// Зупиняємось на кадрі, який бачив той, хто натиснув.
			if math.Abs(float64(position-c.Position)) < 2000 {
				position = c.Position
			}
			r.moveTo(position, now)
		}
		r.say("pause", m, position)
	case "seek":
		r.moveTo(c.Position, now)
		r.say("seek", m, c.Position)
	case "rate":
		if c.Rate < 0.25 || c.Rate > 4 {
			return errRequest
		}
		if c.Rate == r.Rate {
			return nil
		}
		// Швидкість може змінитися ще до призначеного старту.
		if r.Running && now > r.At {
			r.Position, r.At = r.timeline(now), now
		}
		r.Rate = c.Rate
		r.say("rate", m, r.Position)
	case "film":
		if len(c.Film) > maxFilm || c.Film == "" {
			return errRequest
		}
		if c.FilmSeq != r.FilmSeq {
			return nil
		}
		r.Film = c.Film
		r.FilmSeq++
		r.Stay = false
		r.moveTo(c.Position, now)
		r.say("film", m, c.Position)
	case "stay":
		if c.FilmSeq == r.FilmSeq && !r.Stay {
			r.Stay = true
			r.touch()
		}
	case "skip":
		// Чекати далі не будуть: хто відстав, наздожене сам.
		if !r.Playing || r.Running {
			return nil
		}
		for _, o := range r.Members {
			o.Awaited = o.Awaited && o.Ready
		}
		r.say("skip", m, r.Position)
	case "name":
		if len(c.Name) > maxName || c.Name == "" {
			return errRequest
		}
		first := m.Name == ""
		m.Name = c.Name
		if first {
			r.say("join", m, r.timeline(now))
		}
		r.touch()
	case "admit":
		i := slices.IndexFunc(r.Members, func(o *member) bool { return o.ID == c.Member && o.Key != "" })
		if i < 0 || len(c.Box) > maxAnswer || c.Box == "" {
			return nil
		}
		r.Members[i].box, r.Members[i].Key = c.Box, ""
		r.touch()
	case "leave":
		r.leave(m, now)
	default:
		return errRequest
	}
	r.settle(now)
	return nil
}
