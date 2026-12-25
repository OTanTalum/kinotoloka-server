package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"
)

const now = 1_800_000_000

func entry(file string, at, position int64) Entry {
	return Entry{Source: "utp", ReleaseID: "1", FileName: file, Data: "[]", Position: position, Duration: 100, WatchedAt: at}
}

func open(t *testing.T, dir string) *History {
	t.Helper()
	h, err := openHistory(dir)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func syncWith(t *testing.T, h *History, req syncRequest) syncResponse {
	t.Helper()
	res, err := h.Sync(req, now)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestNewestEntryWins(t *testing.T) {
	h := open(t, t.TempDir())
	first := syncWith(t, h, syncRequest{Entries: []Entry{entry("a", now-100, 47)}})
	if len(first.Entries) != 0 {
		t.Fatal("a device got its own entry back")
	}
	// Давніший запис іншого пристрою програє, і той отримує новіший.
	got := syncWith(t, h, syncRequest{Entries: []Entry{entry("a", now-200, 5)}})
	if len(got.Entries) != 1 || got.Entries[0].Position != 47 {
		t.Fatalf("got %+v", got)
	}
	got = syncWith(t, h, syncRequest{Since: got.Revision, Entries: []Entry{entry("a", now-50, 60)}})
	if len(got.Entries) != 0 {
		t.Fatalf("got %+v", got)
	}
	got = syncWith(t, h, syncRequest{Since: first.Revision})
	if len(got.Entries) != 1 || got.Entries[0].Position != 60 {
		t.Fatalf("got %+v", got)
	}
	if again := syncWith(t, h, syncRequest{Since: got.Revision}); len(again.Entries) != 0 {
		t.Fatalf("got %+v", again)
	}
}

func TestClearingRemovesOnlyOlderEntries(t *testing.T) {
	h := open(t, t.TempDir())
	syncWith(t, h, syncRequest{Entries: []Entry{entry("old", now-100, 1), entry("new", now-10, 1)}})
	got := syncWith(t, h, syncRequest{ClearedAt: now - 50})
	if got.ClearedAt != now-50 || len(got.Entries) != 1 || got.Entries[0].FileName != "new" {
		t.Fatalf("got %+v", got)
	}
	syncWith(t, h, syncRequest{Entries: []Entry{entry("old", now-60, 2)}})
	if len(h.state.Entries) != 1 {
		t.Fatal("a cleared entry came back")
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	h := open(t, dir)
	syncWith(t, h, syncRequest{Entries: []Entry{entry("a", now-1, 1)}})
	again := open(t, dir)
	if again.state.Code != h.state.Code || len(again.state.Code) != codeLength {
		t.Fatalf("code %q became %q", h.state.Code, again.state.Code)
	}
	// Пристрій знає номер, якого відновлений сервер ще не має.
	if got := syncWith(t, again, syncRequest{Since: 99}); len(got.Entries) != 1 {
		t.Fatalf("got %+v", got)
	}
	if files, _ := os.ReadDir(dir); len(files) != 1 {
		t.Fatalf("left %v", files)
	}
}

func TestHistoryIsLimitedAndNotFromTheFuture(t *testing.T) {
	h := open(t, t.TempDir())
	var entries []Entry
	for i := range int64(historyLimit + 5) {
		entries = append(entries, entry(strconv.FormatInt(i, 10), now+500-i*10, 1))
	}
	syncWith(t, h, syncRequest{Entries: entries})
	if len(h.state.Entries) != historyLimit || h.state.Entries[0].WatchedAt != now {
		t.Fatalf("%d entries, first %+v", len(h.state.Entries), h.state.Entries[0])
	}
}

func post(t *testing.T, handler http.Handler, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/v1/sync", bytes.NewReader(body)))
	return w
}

func TestRequestsNeedTheCodeAndTheRightTime(t *testing.T) {
	h := open(t, t.TempDir())
	handler, err := newHandler(h, func() time.Time { return time.Unix(now, 0) })
	if err != nil {
		t.Fatal(err)
	}
	seal := func(code string, at int64) []byte {
		box, _ := newBox(code)
		plain, _ := json.Marshal(syncRequest{Now: at, Entries: []Entry{entry("a", now-1, 1)}})
		message, err := box.seal(plain, requestData)
		if err != nil {
			t.Fatal(err)
		}
		return message
	}
	for name, test := range map[string]struct {
		body []byte
		want int
	}{
		"empty":       {nil, 401},
		"wrong code":  {seal("00000000000000000000", now), 401},
		"wrong clock": {seal(h.state.Code, now-3600), 409},
	} {
		if got := post(t, handler, test.body); got.Code != test.want {
			t.Errorf("%s: %d", name, got.Code)
		}
	}
	if len(h.state.Entries) != 0 {
		t.Fatal("a refused request changed the history")
	}

	request := seal(h.state.Code, now)
	got := post(t, handler, request)
	if got.Code != 200 {
		t.Fatal(got.Code)
	}
	box, _ := newBox(h.state.Code)
	if _, err := box.open(got.Body.Bytes(), responseData(request)); err != nil {
		t.Fatal(err)
	}
	// Відповідь на інший запит не підходить.
	if _, err := box.open(got.Body.Bytes(), responseData(seal(h.state.Code, now))); err == nil {
		t.Fatal("a response fits another request")
	}
}
