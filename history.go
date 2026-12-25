package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// historyLimit — скільки записів тримає і сам застосунок.
const historyLimit = 100

// Entry — місце перегляду одного відеофайлу. Час — у секундах Unix.
// Data застосунок пише й читає сам, сервер у нього не заглядає.
type Entry struct {
	Source    string `json:"source"`
	ReleaseID string `json:"releaseId"`
	FileName  string `json:"fileName"`
	Data      string `json:"data"`
	Position  int64  `json:"positionMs"`
	Duration  int64  `json:"durationMs"`
	WatchedAt int64  `json:"watchedAt"`
}

func (e Entry) sameFile(o Entry) bool {
	return e.Source == o.Source && e.ReleaseID == o.ReleaseID && e.FileName == o.FileName
}

type savedEntry struct {
	Entry
	// Revision — номер зміни, з якою запис потрапив на сервер.
	Revision int64 `json:"revision"`
}

type state struct {
	Code      string       `json:"code"`
	Revision  int64        `json:"revision"`
	ClearedAt int64        `json:"clearedAt"`
	Entries   []savedEntry `json:"entries"`
}

// History — спільна історія у файлі.
type History struct {
	mu    sync.Mutex
	path  string
	state state
}

func openHistory(dir string) (*History, error) {
	h := &History{path: filepath.Join(dir, "history.json")}
	data, err := os.ReadFile(h.path)
	if errors.Is(err, fs.ErrNotExist) {
		if h.state.Code, err = newCode(); err != nil {
			return nil, err
		}
		return h, h.save(h.state)
	}
	if err != nil {
		return nil, err
	}
	return h, json.Unmarshal(data, &h.state)
}

// newCode — 20 цифр: їх легко набрати пультом, а перебрати неможливо.
func newCode() (string, error) {
	code := make([]byte, codeLength)
	for i := range code {
		n, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", err
		}
		code[i] = '0' + byte(n.Int64())
	}
	return string(code), nil
}

// save пише в новий файл і лише тоді замінює старий: вимкнення живлення
// не зіпсує історію.
func (h *History) save(s state) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(h.path), "history-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), h.path)
}

type syncRequest struct {
	// Now — годинник пристрою.
	Now int64 `json:"now"`
	// Since — номер зміни, до якої пристрій уже все отримав.
	Since int64 `json:"since"`
	// ClearedAt — коли на пристрої востаннє очистили історію; 0 — ніколи.
	ClearedAt int64   `json:"clearedAt"`
	Entries   []Entry `json:"entries"`
}

type syncResponse struct {
	Revision  int64   `json:"revision"`
	ClearedAt int64   `json:"clearedAt"`
	Entries   []Entry `json:"entries"`
}

// Sync додає новіші записи пристрою й віддає ті, яких він ще не бачив.
func (h *History) Sync(req syncRequest, now int64) (syncResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	next := h.state
	next.Entries = slices.Clone(h.state.Entries)
	revision := h.state.Revision + 1
	changed := false

	if cleared := min(req.ClearedAt, now); cleared > next.ClearedAt {
		next.ClearedAt = cleared
		next.Entries = slices.DeleteFunc(next.Entries, func(e savedEntry) bool {
			return e.WatchedAt <= cleared
		})
		changed = true
	}
	for _, entry := range req.Entries {
		// Запис із майбутнього не поступився б місцем жодному іншому.
		entry.WatchedAt = min(entry.WatchedAt, now)
		if entry.WatchedAt <= next.ClearedAt {
			continue
		}
		saved := savedEntry{entry, revision}
		i := slices.IndexFunc(next.Entries, func(e savedEntry) bool { return e.sameFile(entry) })
		switch {
		case i < 0:
			next.Entries = append(next.Entries, saved)
		case newer(entry, next.Entries[i].Entry):
			next.Entries[i] = saved
		default:
			continue
		}
		changed = true
	}
	if changed {
		slices.SortStableFunc(next.Entries, func(a, b savedEntry) int {
			return int(b.WatchedAt - a.WatchedAt)
		})
		next.Entries = next.Entries[:min(len(next.Entries), historyLimit)]
		next.Revision = revision
		if err := h.save(next); err != nil {
			return syncResponse{}, err
		}
		h.state = next
	}

	since := req.Since
	if since > h.state.Revision {
		// Сервер відновили зі старої копії.
		since = 0
	}
	res := syncResponse{Revision: h.state.Revision, ClearedAt: h.state.ClearedAt, Entries: []Entry{}}
	for _, e := range h.state.Entries {
		own := changed && e.Revision == revision
		if e.Revision > since && !own {
			res.Entries = append(res.Entries, e.Entry)
		}
	}
	return res, nil
}

func newer(a, b Entry) bool {
	return a.WatchedAt > b.WatchedAt || a.WatchedAt == b.WatchedAt && a.Position > b.Position
}
