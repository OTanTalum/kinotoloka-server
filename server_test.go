package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testServer(t *testing.T, dir string) *Server {
	t.Helper()
	accounts, err := openAccounts(dir, 1<<30, time.Unix(now, 0))
	if err != nil {
		t.Fatal(err)
	}
	return newServer(accounts, func() time.Time { return time.Unix(now, 0) })
}

// person — акаунт на одному з пристроїв.
type person struct {
	t       *testing.T
	handler http.Handler
	key     ed25519.PrivateKey
	device  string
	at      int64
}

func newPerson(t *testing.T, s *Server, seed, device byte) person {
	mux := http.NewServeMux()
	s.register(mux)
	return person{t, mux, ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32)),
		strings.Repeat(fmt.Sprintf("%02x", device), 16), now}
}

func (p person) request(method, path string, body any) *http.Request {
	data := []byte{}
	if body != nil {
		data, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	account := base64.RawURLEncoding.EncodeToString(p.key.Public().(ed25519.PublicKey))
	at := strconv.FormatInt(p.at, 10)
	r.Header.Set("X-Account", account)
	r.Header.Set("X-Device", p.device)
	r.Header.Set("X-Time", at)
	r.Header.Set("X-Signature", base64.RawURLEncoding.EncodeToString(
		ed25519.Sign(p.key, signedText(method, r.URL.Path, account, p.device, at, data))))
	return r
}

func (p person) do(r *http.Request, want int) map[string]any {
	p.t.Helper()
	w := httptest.NewRecorder()
	p.handler.ServeHTTP(w, r)
	if w.Code != want {
		p.t.Fatalf("%s %s: %d %s, want %d", r.Method, r.URL.Path, w.Code, w.Body, want)
	}
	var value map[string]any
	json.Unmarshal(w.Body.Bytes(), &value)
	return value
}

func (p person) call(method, path string, body any, want int) map[string]any {
	p.t.Helper()
	return p.do(p.request(method, path, body), want)
}

func (p person) sync(req recordsRequest) recordsResponse {
	p.t.Helper()
	data, _ := json.Marshal(p.call("POST", "/v2/sync", req, 200))
	var res recordsResponse
	json.Unmarshal(data, &res)
	return res
}

func record(id string, at int64) Record {
	return Record{ID: id, At: at, Blob: id + strconv.FormatInt(at, 10)}
}

func TestDevicesOfOneAccountShareHistory(t *testing.T) {
	s := testServer(t, t.TempDir())
	phone, tv, stranger := newPerson(t, s, 1, 1), newPerson(t, s, 1, 2), newPerson(t, s, 2, 3)
	first := phone.sync(recordsRequest{Records: []Record{record("a", now-100)}})
	if len(first.Records) != 0 {
		t.Fatal("a device got its own record back")
	}
	got := tv.sync(recordsRequest{Records: []Record{record("a", now-200), record("b", now-50)}})
	if len(got.Records) != 1 || got.Records[0].At != now-100 {
		t.Fatalf("got %+v", got)
	}
	got = phone.sync(recordsRequest{CreatedAt: first.CreatedAt, Since: first.Revision})
	if len(got.Records) != 1 || got.Records[0].ID != "b" {
		t.Fatalf("got %+v", got)
	}
	if got := stranger.sync(recordsRequest{}); len(got.Records) != 0 {
		t.Fatalf("a stranger got %+v", got)
	}
}

func TestClearingAndLimits(t *testing.T) {
	s := testServer(t, t.TempDir())
	p := newPerson(t, s, 1, 1)
	p.sync(recordsRequest{Records: []Record{record("old", now-100), record("new", now-10)}})
	got := p.sync(recordsRequest{Cleared: Mark{now - 50, "x"}})
	if got.Cleared != (Mark{now - 50, "x"}) || len(got.Records) != 1 || got.Records[0].ID != "new" {
		t.Fatalf("got %+v", got)
	}
	p.call("POST", "/v2/sync", recordsRequest{Records: []Record{record("future", now+3600)}}, 400)
	p.call("POST", "/v2/sync", recordsRequest{Records: []Record{{"big", now, strings.Repeat("x", maxBlob+1)}}}, 400)
}

func TestLostDataIsSentAgain(t *testing.T) {
	p := newPerson(t, testServer(t, t.TempDir()), 1, 1)
	p.sync(recordsRequest{Records: []Record{record("a", now-1)}})
	// Інший пристрій встиг наповнити новий акаунт, номер зміни той самий.
	got := p.sync(recordsRequest{CreatedAt: now - 9999, Since: 1})
	if got.CreatedAt != now || len(got.Records) != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestSignature(t *testing.T) {
	p := newPerson(t, testServer(t, t.TempDir()), 1, 1)
	for name, spoil := range map[string]func(r *http.Request){
		"body":    func(r *http.Request) { r.Body = http.NoBody },
		"device":  func(r *http.Request) { r.Header.Set("X-Device", strings.Repeat("ff", 16)) },
		"path":    func(r *http.Request) { r.Header.Set("X-Account", "../../etc/passwd") },
		"account": func(r *http.Request) { r.Header.Del("X-Account") },
	} {
		t.Run(name, func(t *testing.T) {
			r := p.request("POST", "/v2/sync", recordsRequest{})
			spoil(r)
			p.do(r, 401)
		})
	}
	p.at = now - 3600
	p.call("POST", "/v2/sync", recordsRequest{}, 409)
}

func TestRemovedDeviceLosesAccess(t *testing.T) {
	dir := t.TempDir()
	s := testServer(t, dir)
	phone, tv := newPerson(t, s, 1, 1), newPerson(t, s, 1, 2)
	phone.sync(recordsRequest{Name: "phone"})
	tv.sync(recordsRequest{Name: "tv"})
	if got := phone.call("GET", "/v2/devices", nil, 200)["devices"].([]any); len(got) != 2 {
		t.Fatal(got)
	}
	phone.call("DELETE", "/v2/devices/"+tv.device, nil, 400)
	phone.call("DELETE", "/v2/devices/"+tv.device, map[string]string{"mark": "sealed"}, 200)
	tv.call("POST", "/v2/sync", recordsRequest{}, 403)
	tv.call("GET", "/v2/devices", nil, 403)
	w := httptest.NewRecorder()
	tv.handler.ServeHTTP(w, tv.request("GET", "/v2/devices", nil))
	if strings.TrimSpace(w.Body.String()) != "sealed" {
		t.Fatalf("no proof of the removal: %q", w.Body)
	}
	tv.call("POST", "/v2/pairing", nil, 403)
	tv.call("DELETE", "/v2/devices/"+phone.device, map[string]string{"mark": "x"}, 403)
	// Перезапуск цього не змінює.
	newPerson(t, testServer(t, dir), 1, 2).call("POST", "/v2/sync", recordsRequest{}, 403)

	phone.call("DELETE", "/v2/devices/"+phone.device, map[string]string{"mark": "x"}, 200)
	if again := testServer(t, dir); len(again.accounts.files) != 0 || again.accounts.total != 0 {
		t.Fatal("an empty account is left")
	}
}

func TestPairing(t *testing.T) {
	s := testServer(t, t.TempDir())
	clock := time.Unix(now, 0)
	s.now = func() time.Time { return clock }
	old, stranger := newPerson(t, s, 1, 1), newPerson(t, s, 2, 2)
	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	other := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32))
	claim := func(code, key string, want int) {
		t.Helper()
		data, _ := json.Marshal(Claim{key, "TV"})
		old.do(httptest.NewRequest("POST", "/v2/pairing/"+code+"/claim", bytes.NewReader(data)), want)
	}
	result := func(code, key string, want int) any {
		t.Helper()
		return old.do(httptest.NewRequest("GET", "/v2/pairing/"+code+"/answer?key="+key, nil), want)["answer"]
	}
	create := func() string { return old.call("POST", "/v2/pairing", nil, 200)["code"].(string) }

	stale := create()
	code := create()
	if len(code) != 6 {
		t.Fatal(code)
	}
	claim(stale, key, 404)
	if got := old.call("GET", "/v2/pairing/"+code, nil, 200)["claim"]; got != nil {
		t.Fatal(got)
	}
	claim(code, key, 200)
	claim(code, key, 200)
	claim(code, other, 410)
	stranger.call("GET", "/v2/pairing/"+code, nil, 404)
	stranger.call("POST", "/v2/pairing/"+code+"/answer", map[string]string{"publicKey": key, "answer": "x"}, 404)
	if got := result(code, key, 200); got != nil {
		t.Fatal(got)
	}
	// Підтверджують саме той пристрій, який показано.
	old.call("POST", "/v2/pairing/"+code+"/answer", map[string]string{"publicKey": other, "answer": "x"}, 410)
	old.call("POST", "/v2/pairing/"+code+"/answer", map[string]string{"publicKey": key, "answer": "secret"}, 200)
	old.call("DELETE", "/v2/pairing/"+code, nil, 200)
	if got := result(code, key, 200); got != "secret" {
		t.Fatal(got)
	}
	result(code, other, 404)

	code = create()
	clock = clock.Add(pairingAge)
	old.at = clock.Unix()
	claim(code, key, 404)
}

func TestGuessingIsLimited(t *testing.T) {
	s := testServer(t, t.TempDir())
	p := newPerson(t, s, 1, 1)
	last := 0
	for range 30 {
		body := `{"publicKey":"` + strings.Repeat("A", 43) + `","name":"x"}`
		w := httptest.NewRecorder()
		p.handler.ServeHTTP(w, httptest.NewRequest("POST", "/v2/pairing/000000/claim", strings.NewReader(body)))
		last = w.Code
	}
	if last != 429 {
		t.Fatal(last)
	}
}

func TestClientAddress(t *testing.T) {
	for from, want := range map[string]string{
		"1.2.3.4:5":                 "1.2.3.4",
		"[::ffff:1.2.3.4]:5":        "1.2.3.4",
		"[2001:db8:1:2:3:4:5:6]:80": "2001:db8:1:2::/64",
	} {
		if got := clientAddress(&http.Request{RemoteAddr: from}); got != want {
			t.Errorf("%s: %s", from, got)
		}
	}
}

func TestPages(t *testing.T) {
	p := newPerson(t, testServer(t, t.TempDir()), 1, 1)
	w := httptest.NewRecorder()
	p.handler.ServeHTTP(w, httptest.NewRequest("GET", "/pair", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "kinotoloka://pair/") {
		t.Fatal(w.Code, w.Body)
	}
}

// endless — тіло, яке не можна читати.
type endless struct{ t *testing.T }

func (e endless) Read([]byte) (int, error) {
	e.t.Error("the body was read")
	return 0, io.EOF
}

func TestBodyIsReadOnlyAfterCheapChecks(t *testing.T) {
	s := testServer(t, t.TempDir())
	p := newPerson(t, s, 1, 1)
	p.do(httptest.NewRequest("POST", "/v2/sync", endless{t}), 401)

	// Усім, крім обміну історією, досить малого тіла.
	large := p.request("POST", "/v2/pairing", nil)
	large.Body, large.ContentLength = io.NopCloser(endless{t}), maxSmallBody+1
	p.do(large, 413)

	// Одна адреса не займе всю пам'ять, а інша ще вміститься.
	address := clientAddress(large)
	for s.history.enter(address, maxBody) {
	}
	busy := p.request("POST", "/v2/sync", nil)
	busy.Body, busy.ContentLength = io.NopCloser(endless{t}), -1
	p.do(busy, 503)
	busy = p.request("POST", "/v2/sync", recordsRequest{})
	busy.RemoteAddr = "9.9.9.9:1"
	p.do(busy, 200)
	for range maxBodiesOfAddress / maxBody {
		s.history.leave(address, maxBody)
	}
	for _, gate := range []*Gate{s.history, s.small} {
		if gate.total != 0 || len(gate.addresses) != 0 {
			t.Fatalf("%d bytes are still taken", gate.total)
		}
	}
}

func TestBodySizes(t *testing.T) {
	for _, c := range []struct {
		size, length int64
		want         error
	}{
		{0, 0, nil}, {5, 5, nil}, {5000, -1, nil}, {maxSmallBody, maxSmallBody, nil}, {maxSmallBody, -1, nil},
		{maxSmallBody + 1, -1, errTooLarge}, {maxSmallBody + 1, maxSmallBody + 1, errTooLarge},
	} {
		gate := newGate(maxSmallBody, maxSmallBodies, maxSmallBodiesOfAddress, smallBodyTime)
		sent := bytes.Repeat([]byte("x"), int(c.size))
		r := httptest.NewRequest("POST", "/", bytes.NewReader(sent))
		r.ContentLength = c.length
		body, done, err := gate.read(httptest.NewRecorder(), r)
		if err != c.want {
			t.Fatalf("%d of %d: %v", c.size, c.length, err)
		}
		if err == nil {
			if !bytes.Equal(body, sent) {
				t.Fatalf("%d of %d: got %d bytes", c.size, c.length, len(body))
			}
			done()
		}
		if gate.total != 0 {
			t.Fatalf("%d of %d: %d bytes are still taken", c.size, c.length, gate.total)
		}
	}
}

// slowConnections обіцяють серверу повні тіла, але надсилають лише початок.
func slowConnections(t *testing.T, address, path string, count int, length int64) []net.Conn {
	var opened []net.Conn
	for range count {
		c, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		fmt.Fprintf(c, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n{", path, length)
		opened = append(opened, c)
	}
	return opened
}

func TestSlowConnectionsDoNotBlockOthers(t *testing.T) {
	dir := t.TempDir()
	history, err := openHistory(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := testServer(t, dir)
	s.small.time = 200 * time.Millisecond
	handler, err := newHandler(history, s)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	address := server.Listener.Addr().String()
	slowConnections(t, address, "/v1/sync", 100, maxBody)
	small := slowConnections(t, address, "/v2/pairing/000000/claim", 100, maxSmallBody)
	taken := func(gate *Gate) int64 {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.total
	}
	for start := time.Now(); taken(s.history) < 100*firstPart; time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("%d bytes are taken", taken(s.history))
		}
	}
	// Та сама адреса, та ще є місце і для історії, і для решти.
	p := newPerson(t, s, 1, 1)
	p.handler = handler
	for _, r := range []*http.Request{
		p.request("POST", "/v2/sync", recordsRequest{}),
		p.request("POST", "/v2/rooms/create", roomRequest{ID: testRoom, Film: "film", Name: "a"}),
	} {
		r.RemoteAddr = "127.0.0.1:1"
		p.do(r, 200)
	}
	// Тих, хто не надіслав навіть малого тіла, сервер відключає.
	for _, c := range small {
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadAll(c); err != nil {
			t.Fatal(err)
		}
	}
	if taken(s.small) != 0 {
		t.Fatalf("%d bytes are still taken", taken(s.small))
	}
}

func TestDiskSpaceIsLimited(t *testing.T) {
	dir := t.TempDir()
	s := testServer(t, dir)
	clock := time.Unix(now, 0)
	s.now = func() time.Time { return clock }
	var big recordsRequest
	for i := range int64(30) {
		big.Records = append(big.Records, Record{strconv.FormatInt(i, 10), now - i, strings.Repeat("x", 40<<10)})
	}
	first := newPerson(t, s, 1, 1)
	created := first.sync(big).CreatedAt
	size := s.accounts.total
	if size > maxAccount+10<<10 {
		t.Fatalf("one account takes %d", size)
	}
	if got := first.sync(recordsRequest{}); got.CreatedAt != created || got.Records[0].At != now {
		t.Fatal("the newest record is gone")
	}

	s.accounts.maxTotal = size + 1000
	second := newPerson(t, s, 2, 2)
	second.call("POST", "/v2/sync", big, 503)
	// Першого давно не видно, тож він поступається місцем.
	clock = clock.Add(evictAge + time.Hour)
	second.at = clock.Unix()
	second.sync(big)
	if len(s.accounts.files) != 1 || s.accounts.total > s.accounts.maxTotal {
		t.Fatalf("%d accounts, %d bytes", len(s.accounts.files), s.accounts.total)
	}
	// Облік збігається з диском і після перезапуску.
	again, err := openAccounts(dir, 1<<30, time.Now())
	if err != nil || again.total != s.accounts.total {
		t.Fatal(err, again.total, s.accounts.total)
	}
	again, err = openAccounts(dir, 1<<30, time.Now().Add(abandonedAge+time.Hour))
	if err != nil || len(again.files) != 0 {
		t.Fatal(err, again.files)
	}
}
