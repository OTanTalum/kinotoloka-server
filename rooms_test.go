package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// party — кімната з глядачами й годинником, який веде тест.
type party struct {
	t   *testing.T
	r   *room
	now int64
}

func newParty(t *testing.T, names ...string) *party {
	p := &party{t: t, r: newRoom("film", 60_000), now: 1_000}
	for _, name := range names {
		p.join(name)
	}
	return p
}

func (p *party) join(name string) {
	p.t.Helper()
	if _, err := p.r.join(caller{name, name}, name, "", p.now); err != nil {
		p.t.Fatal(err)
	}
}

func (p *party) who(name string) *member { return p.r.find(caller{name, name}) }

func (p *party) report(name, state string, position int64) {
	m := p.who(name)
	p.r.hear(m, p.now)
	p.r.accept(m, report{Step: p.r.Step, State: state, Position: position}, p.now)
}

// ready — усі названі стали на поточне місце.
func (p *party) ready(names ...string) {
	for _, name := range names {
		p.report(name, stateReady, p.r.timeline(p.now))
	}
}

func (p *party) do(name string, c command) {
	p.t.Helper()
	if err := p.r.do(p.who(name), c, p.now); err != nil {
		p.t.Fatal(err)
	}
}

func (p *party) want(running bool, position int64) {
	p.t.Helper()
	if got := p.r.timeline(p.now); p.r.Running != running || got != position {
		p.t.Fatalf("running %v at %d, want %v at %d", p.r.Running, got, running, position)
	}
}

// watching — двоє вже дивляться, минуло десять секунд.
func watching(t *testing.T) *party {
	p := newParty(t, "a", "b")
	p.ready("a", "b")
	p.do("a", command{Kind: "play"})
	p.now += startLead + 10_000
	p.ready("a", "b")
	p.want(true, 70_000)
	return p
}

func TestFilmStartsWhenEveryoneIsReady(t *testing.T) {
	p := newParty(t, "a", "b")
	p.ready("a")
	p.do("a", command{Kind: "play"})
	p.want(false, 60_000)
	p.now += 5_000
	p.ready("a", "b")
	p.want(true, 60_000)
	p.now += startLead + 3_000
	p.want(true, 63_000)
}

func TestPauseStopsOnTheFrameItsAuthorSaw(t *testing.T) {
	p := watching(t)
	p.do("b", command{Kind: "pause", Position: 69_800})
	p.want(false, 69_800)
	// Ніхто не починає, доки всі не стали на той самий кадр.
	p.do("a", command{Kind: "play"})
	p.want(false, 69_800)
	p.ready("a", "b")
	p.want(true, 69_800)
}

func TestEveryoneWaitsForTheSlowOneAndLosesNothing(t *testing.T) {
	p := watching(t)
	p.now += 1_000
	p.report("b", stateStalled, 69_500)
	p.want(false, 69_500)
	p.ready("a")
	p.want(false, 69_500)
	p.now += 20_000
	p.ready("a", "b")
	p.want(true, 69_500)
}

func TestTheSlowOneCatchesUpWhenOthersDoNotWait(t *testing.T) {
	p := watching(t)
	p.report("b", stateStalled, 70_000)
	p.ready("a")
	p.do("a", command{Kind: "skip"})
	p.want(true, 70_000)
	p.now += startLead + 5_000
	p.report("b", stateStalled, 71_000)
	p.want(true, 75_000)
	// Наздогнав: тепер на нього знову чекають.
	p.ready("b")
	p.report("b", stateStalled, 75_000)
	p.want(false, 75_000)
}

func TestLatecomerDoesNotStopTheFilm(t *testing.T) {
	p := watching(t)
	p.join("c")
	p.want(true, 70_000)
	p.report("c", stateLoading, 0)
	p.want(true, 70_000)
	p.ready("c")
	if !p.who("c").Awaited {
		t.Fatal("a viewer who caught up is not awaited")
	}
}

func TestSeekGathersEveryone(t *testing.T) {
	p := watching(t)
	p.do("a", command{Kind: "seek", Position: 600_000})
	p.want(false, 600_000)
	p.ready("a", "b")
	p.want(true, 600_000)
}

func TestLostConnection(t *testing.T) {
	p := watching(t)
	p.now += lostAfter + 1
	p.ready("a")
	p.r.tick(p.now)
	if !p.who("b").Lost || !p.r.Running {
		t.Fatal("the film must go on")
	}
	// Повернувся й відстав: спершу наздоганяє.
	p.report("b", stateStalled, 0)
	if p.who("b").Lost || !p.r.Running {
		t.Fatal("a returned viewer stopped the film")
	}
}

func TestFilmDoesNotStartByItselfInAnEmptyRoom(t *testing.T) {
	p := watching(t)
	p.report("b", stateAway, 70_000)
	for p.now < 1_000+goneAfter*2 {
		p.now += 5_000
		p.ready("a")
		p.r.tick(p.now)
	}
	if p.who("b") != nil || p.r.Playing {
		t.Fatalf("got %+v", p.r)
	}
}

func TestEmptyRoomWaitsForItsViewers(t *testing.T) {
	p := watching(t)
	p.do("a", command{Kind: "leave"})
	p.want(true, 70_000)
	p.now += 1_000
	p.do("b", command{Kind: "leave"})
	p.now += 20 * 60_000
	p.join("a")
	p.want(false, 71_000)
	p.ready("a")
	p.want(false, 71_000)
	p.do("a", command{Kind: "play"})
	p.want(true, 71_000)
}

func TestEveryoneLosesTheConnection(t *testing.T) {
	// Роутер перезапустився: в усіх грало далі.
	p := watching(t)
	p.now += outage
	p.r.tick(p.now)
	p.join("a")
	p.want(true, 70_000+outage)
	// Телевізор вимкнули з розетки: фільм лишився там, де його бачили.
	p = watching(t)
	p.now += outage + 1
	p.r.tick(p.now)
	p.join("a")
	p.want(false, 70_000)
}

func TestLeavingReleasesTheOthers(t *testing.T) {
	p := watching(t)
	p.report("b", stateStalled, 70_000)
	p.ready("a")
	p.do("b", command{Kind: "leave"})
	p.want(true, 70_000)
}

func TestNextEpisodeStartsOnce(t *testing.T) {
	p := watching(t)
	p.do("a", command{Kind: "film", FilmSeq: 1, Film: "next"})
	p.do("b", command{Kind: "film", FilmSeq: 1, Film: "next"})
	if p.r.FilmSeq != 2 || p.r.Film != "next" {
		t.Fatalf("got %+v", p.r)
	}
	p.want(false, 0)
	p.ready("a", "b")
	p.want(true, 0)
}

func TestSpeedKeepsThePlace(t *testing.T) {
	p := watching(t)
	p.do("a", command{Kind: "rate", Rate: 2})
	p.want(true, 70_000)
	p.now += 1_000
	p.want(true, 72_000)
}

const testRoom = "0123456789abcdef"

func (p person) room(path string, req roomRequest, want int) roomView {
	p.t.Helper()
	data, _ := json.Marshal(p.call("POST", "/v2/rooms/"+path, req, want))
	var view roomView
	json.Unmarshal(data, &view)
	return view
}

func TestGuestJoinsByDigits(t *testing.T) {
	s := testServer(t, t.TempDir())
	host, guest := newPerson(t, s, 1, 1), newPerson(t, s, 2, 2)
	created := host.room("create", roomRequest{ID: testRoom, Film: "film", Name: "host", Invite: true}, 200)
	if len(created.Code) != 6 || created.Film != "film" || len(created.Members) != 1 {
		t.Fatalf("got %+v", created)
	}
	key := strings.Repeat("A", 43)
	guest.room("sync", roomRequest{ID: testRoom}, 404)
	guest.room("join", roomRequest{Code: created.Code}, 400)
	joined := guest.room("join", roomRequest{Code: created.Code, Key: key, Name: "secret"}, 200)
	if joined.ID != testRoom || joined.Box != "" || joined.Code != "" {
		t.Fatalf("got %+v", joined)
	}
	seen := host.room("sync", roomRequest{ID: testRoom, FilmSeq: 1}, 200)
	if seen.Film != "" || len(seen.Members) != 2 || seen.Members[1].Key != key || seen.Members[1].Name != "" {
		t.Fatalf("got %+v", seen)
	}
	host.room("sync", roomRequest{ID: testRoom, Command: &command{Kind: "admit", Member: joined.Me, Box: "sealed"}}, 200)
	if got := guest.room("sync", roomRequest{ID: testRoom}, 200); got.Box != "sealed" || got.Members[1].Key != "" {
		t.Fatalf("got %+v", got)
	}
	guest.room("sync", roomRequest{ID: testRoom, Command: &command{Kind: "leave"}}, 200)
	guest.room("sync", roomRequest{ID: testRoom}, 404)
}

func TestRoomsAndDigitsExpire(t *testing.T) {
	s := testServer(t, t.TempDir())
	clock := time.Unix(now, 0)
	s.now = func() time.Time { return clock }
	s.rooms = newRooms(s.now)
	host, guest := newPerson(t, s, 1, 1), newPerson(t, s, 2, 2)
	code := host.room("create", roomRequest{ID: testRoom, Film: "film", Name: "host", Invite: true}, 200).Code
	clock = clock.Add(roomCodeAge)
	host.at, guest.at = clock.Unix(), clock.Unix()
	guest.room("join", roomRequest{Code: code, Key: strings.Repeat("A", 43)}, 404)
	guest.room("join", roomRequest{ID: testRoom, Name: "guest"}, 200)
	clock = clock.Add(roomAge + time.Second)
	host.at, guest.at = clock.Unix(), clock.Unix()
	guest.room("join", roomRequest{ID: testRoom, Name: "guest"}, 404)
	if len(s.rooms.codes) != 0 {
		t.Fatal("an old code is left")
	}
}

func TestNewsArrivesAtOnce(t *testing.T) {
	accounts, err := openAccounts(t.TempDir(), 1<<20, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(accounts, time.Now)
	host, guest := newPerson(t, s, 1, 1), newPerson(t, s, 2, 2)
	host.at, guest.at = time.Now().Unix(), time.Now().Unix()
	host.room("create", roomRequest{ID: testRoom, Film: "film", Name: "host"}, 200)
	view := guest.room("join", roomRequest{ID: testRoom, Name: "guest"}, 200)

	var wait sync.WaitGroup
	wait.Go(func() {
		time.Sleep(50 * time.Millisecond)
		w := httptest.NewRecorder()
		host.handler.ServeHTTP(w, host.request("POST", "/v2/rooms/sync",
			roomRequest{ID: testRoom, Command: &command{Kind: "seek", Position: 5_000}}))
	})
	start := time.Now()
	got := guest.room("sync", roomRequest{ID: testRoom, Seen: view.Version, Hold: 5_000}, 200)
	wait.Wait()
	if got.Position != 5_000 || time.Since(start) > 2*time.Second || got.Sent-got.Received < 40 {
		t.Fatalf("got %+v after %v", got, time.Since(start))
	}
	// Без новин відповідь приходить після паузи.
	start = time.Now()
	guest.room("sync", roomRequest{ID: testRoom, Seen: got.Version, Hold: 100}, 200)
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("the answer came too early")
	}
}

func TestWatchPage(t *testing.T) {
	p := newPerson(t, testServer(t, t.TempDir()), 1, 1)
	w := httptest.NewRecorder()
	p.handler.ServeHTTP(w, httptest.NewRequest("GET", "/watch", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "kinotoloka://watch/") {
		t.Fatal(w.Code, w.Body)
	}
}

func TestOneAddressCannotTakeAllRooms(t *testing.T) {
	s := newRooms(time.Now)
	create := func(n int, address string) error {
		who := caller{fmt.Sprint("account", n), "device"}
		_, err := s.create(who, address, roomRequest{ID: fmt.Sprintf("%016d", n), Film: "film", Name: "a"})
		return err
	}
	for n := range maxRoomsPerAddress {
		if err := create(n, "a"); err != nil {
			t.Fatal(err)
		}
	}
	if err := create(100, "a"); err != errLimit {
		t.Fatalf("got %v", err)
	}
	if err := create(101, "b"); err != nil {
		t.Fatal(err)
	}
	// Кімната, з якої всі вийшли, поступається новій.
	left := fmt.Sprintf("%016d", 3)
	s.open[left].remove(s.open[left].Members[0], "leave", s.clock())
	if err := create(102, "a"); err != nil {
		t.Fatal(err)
	}
	if s.open[left] != nil || len(s.open) != maxRoomsPerAddress+1 {
		t.Fatalf("%d rooms are open", len(s.open))
	}
}

func TestFullRoomKeepsTheGuestInTheirOwn(t *testing.T) {
	s := newRooms(time.Now)
	const own = "own-0123456789abcdef"
	guest := caller{"guest", "device"}
	for id, c := range map[string]caller{testRoom: {"host", "device"}, own: guest} {
		if _, err := s.create(c, "a", roomRequest{ID: id, Film: "film", Name: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n < maxMembers; n++ {
		if _, err := s.join(caller{fmt.Sprint(n), "device"}, roomRequest{ID: testRoom, Name: "a"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.join(guest, roomRequest{ID: testRoom, Name: "a"}); err != errTaken {
		t.Fatalf("got %v", err)
	}
	if s.open[own].find(guest) == nil {
		t.Fatal("the guest lost their own room")
	}
}

// again — той самий запит, перехоплений у мережі.
func (p person) again(r *http.Request, path string, req roomRequest) *http.Request {
	copied := p.request("POST", "/v2/rooms/"+path, req)
	copied.Header = r.Header.Clone()
	return copied
}

func TestRepeatedRequestsChangeNothing(t *testing.T) {
	s := testServer(t, t.TempDir())
	clock := time.Unix(now, 0)
	s.now = func() time.Time { return clock }
	s.rooms = newRooms(s.now)
	host := newPerson(t, s, 1, 1)
	host.room("create", roomRequest{ID: testRoom, Film: "film", Name: "host"}, 200)
	seek := roomRequest{ID: testRoom, Invite: true, Command: &command{Kind: "seek", Position: 5_000}}
	first := host.request("POST", "/v2/rooms/sync", seek)
	host.do(first, 200)
	host.room("sync", roomRequest{ID: testRoom, Command: &command{Kind: "seek", Position: 90_000}}, 200)

	// Відповідь є, бо свій запит міг повторити й сам застосунок.
	got := host.do(host.again(first, "sync", seek), 200)
	if got["positionMs"] != 90_000.0 || got["code"] != nil {
		t.Fatalf("got %v", got)
	}
	clock = clock.Add(maxClockSkew)
	got = host.do(host.again(first, "sync", seek), 200)
	if got["positionMs"] != 90_000.0 {
		t.Fatalf("got %v", got)
	}

	// Повторений вхід не вертає того, хто пішов, і не забирає його звідти, де він зараз.
	host.at = clock.Unix()
	enter := roomRequest{ID: testRoom, Name: "host"}
	joined := host.request("POST", "/v2/rooms/join", enter)
	host.do(joined, 200)
	host.do(host.again(joined, "join", enter), 200)
	const other = "other-0123456789abcdef"
	host.room("create", roomRequest{ID: other, Film: "film", Name: "host"}, 200)
	host.do(host.again(joined, "join", enter), 410)
	host.room("sync", roomRequest{ID: other}, 200)
}

func TestSeenRequestsAreForgottenInTime(t *testing.T) {
	seen := newSeenRequests()
	age := proofAge.Milliseconds()
	if seen.repeated("a", 0) || !seen.repeated("a", age) || seen.repeated("b", 3*age) || seen.repeated("a", 6*age) {
		t.Fatal("a request must be remembered while its signature is valid, and not much longer")
	}
}

func TestRemovedDeviceLeavesTheRoom(t *testing.T) {
	s := testServer(t, t.TempDir())
	old, lost := newPerson(t, s, 1, 1), newPerson(t, s, 1, 2)
	old.sync(recordsRequest{Name: "old"})
	lost.sync(recordsRequest{Name: "lost"})
	lost.room("create", roomRequest{ID: testRoom, Film: "film", Name: "lost"}, 200)
	old.call("DELETE", "/v2/devices/"+lost.device, map[string]string{"mark": "sealed"}, 200)
	lost.room("sync", roomRequest{ID: testRoom}, 404)
	lost.room("join", roomRequest{ID: testRoom, Name: "lost"}, 403)
}
