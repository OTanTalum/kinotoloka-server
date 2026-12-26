package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// maxBlob — межа одного зашифрованого запису.
	maxBlob    = 48 << 10
	maxName    = 1 << 10
	maxDevices = 20
	// maxAccount — межа записів одного акаунта; давніші поступаються новим.
	maxAccount = 1 << 20
	// maxRemoved — скільки від'єднаних пристроїв пам'ятати.
	maxRemoved = 100
	// seenStep — як часто оновлювати час останнього зв'язку на диску.
	seenStep = time.Hour
	// abandonedAge — після якого мовчання акаунт видаляється, evictAge — те
	// саме, коли місце скінчилося. Якщо людина повернеться, її пристрої
	// надішлють історію знову.
	abandonedAge = 365 * 24 * time.Hour
	evictAge     = 30 * 24 * time.Hour
	purgePeriod  = 24 * time.Hour
)

// Record — зашифроване місце перегляду. ID застосунок обчислює із секретом
// акаунта, тож сервер не знає, про який фільм мова. At — у секундах Unix,
// підробити його заважає шифрування запису.
type Record struct {
	ID   string `json:"id"`
	At   int64  `json:"at"`
	Blob string `json:"blob"`
}

type savedRecord struct {
	Record
	Revision int64 `json:"revision"`
}

// Mark — коли історію востаннє очищено.
type Mark struct {
	At   int64  `json:"at"`
	Blob string `json:"blob"`
}

// Device — пристрій акаунта. Назву зашифровано.
type Device struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	AddedAt int64  `json:"addedAt"`
	SeenAt  int64  `json:"seenAt"`
}

// Removal — від'єднаний пристрій. Mark запечатано ключем акаунта, це доказ для
// самого пристрою.
type Removal struct {
	ID   string `json:"id"`
	Mark string `json:"mark"`
}

type account struct {
	// CreatedAt відрізняє акаунт від свого попередника, якщо сервер втратив дані.
	CreatedAt int64         `json:"createdAt"`
	Revision  int64         `json:"revision"`
	Cleared   Mark          `json:"cleared"`
	Records   []savedRecord `json:"records"`
	Devices   []Device      `json:"devices"`
	Removed   []Removal     `json:"removed"`
}

// Accounts — анонімні акаунти, кожен у своєму файлі.
type Accounts struct {
	mu       sync.Mutex
	dir      string
	files    map[string]accountFile
	total    int64
	maxTotal int64
	purgedAt time.Time
}

// accountFile — розмір файлу й час зміни. Файл активного акаунта змінюється
// щонайменше раз на seenStep, тож це і час останнього зв'язку.
type accountFile struct {
	size int64
	seen time.Time
}

func openAccounts(dir string, maxTotal int64, now time.Time) (*Accounts, error) {
	a := &Accounts{dir: filepath.Join(dir, "accounts"), files: map[string]accountFile{}, maxTotal: maxTotal}
	if err := os.MkdirAll(a.dir, 0o700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(a.dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			// Недописаний файл після вимкнення живлення.
			if strings.HasSuffix(entry.Name(), ".tmp") {
				os.Remove(filepath.Join(a.dir, entry.Name()))
			}
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		a.files[id] = accountFile{info.Size(), info.ModTime()}
		a.total += info.Size()
	}
	return a, a.purge(now)
}

// purge раз на добу видаляє давно покинуті акаунти.
func (a *Accounts) purge(now time.Time) error {
	if now.Sub(a.purgedAt) < purgePeriod {
		return nil
	}
	a.purgedAt = now
	for id, file := range a.files {
		if now.Sub(file.seen) > abandonedAge {
			if err := a.delete(id); err != nil {
				return err
			}
		}
	}
	return nil
}

// makeRoom звільняє місце для size байтів, починаючи з найдавніше покинутих.
func (a *Accounts) makeRoom(id string, size int64, now time.Time) error {
	for a.total-a.files[id].size+size > a.maxTotal {
		oldest, seen := "", now.Add(-evictAge)
		for other, file := range a.files {
			if other != id && file.seen.Before(seen) {
				oldest, seen = other, file.seen
			}
		}
		if oldest == "" {
			return errBusy
		}
		if err := a.delete(oldest); err != nil {
			return err
		}
	}
	return nil
}

func (a *Accounts) save(id string, acc *account, now time.Time) error {
	data, err := json.Marshal(acc)
	if err != nil {
		return err
	}
	size := int64(len(data))
	// Місце шукаємо, лише якщо файл росте: очистити історію можна завжди.
	if size > a.files[id].size {
		if err := a.makeRoom(id, size, now); err != nil {
			return err
		}
	}
	if err := writeFile(a.path(id), data); err != nil {
		return err
	}
	a.total += size - a.files[id].size
	a.files[id] = accountFile{size, now}
	return nil
}

func (a *Accounts) delete(id string) error {
	if err := os.Remove(a.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	a.total -= a.files[id].size
	delete(a.files, id)
	return nil
}

// path безпечний: номер уже перевірено як base64url.
func (a *Accounts) path(id string) string { return filepath.Join(a.dir, id+".json") }

func (a *Accounts) load(id string) (*account, error) {
	data, err := os.ReadFile(a.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	var acc account
	return &acc, json.Unmarshal(data, &acc)
}

type recordsRequest struct {
	// CreatedAt і Since — з попередньої відповіді; 0 — обміну ще не було.
	CreatedAt int64    `json:"createdAt"`
	Since     int64    `json:"since"`
	Name      string   `json:"name"`
	Cleared   Mark     `json:"cleared"`
	Records   []Record `json:"records"`
}

type recordsResponse struct {
	CreatedAt int64    `json:"createdAt"`
	Revision  int64    `json:"revision"`
	Cleared   Mark     `json:"cleared"`
	Records   []Record `json:"records"`
}

func (r recordsRequest) valid(now int64) bool {
	latest := now + int64(maxClockSkew/time.Second)
	if len(r.Name) > maxName || len(r.Records) > historyLimit ||
		r.Cleared.At > latest || len(r.Cleared.Blob) > maxName {
		return false
	}
	return !slices.ContainsFunc(r.Records, func(e Record) bool {
		return e.ID == "" || len(e.ID) > 64 || len(e.Blob) > maxBlob || e.At > latest
	})
}

// Sync додає новіші записи пристрою й віддає ті, яких він ще не бачив.
// Невідомий акаунт або пристрій додається сам: підпис уже довів, що ключ
// акаунта в нього є. allowNew не дає одній адресі створювати акаунти без ліку.
func (a *Accounts) Sync(id, device string, req recordsRequest, now int64, allowNew func() bool) (recordsResponse, error) {
	if !req.valid(now) {
		return recordsResponse{}, errRequest
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.purge(time.Unix(now, 0)); err != nil {
		return recordsResponse{}, err
	}
	acc, err := a.load(id)
	if errors.Is(err, errNotFound) {
		if !allowNew() {
			return recordsResponse{}, errLimit
		}
		acc = &account{CreatedAt: now}
	} else if err != nil {
		return recordsResponse{}, err
	}
	changed, err := acc.touch(device, req.Name, now)
	if err != nil {
		return recordsResponse{}, err
	}
	before := acc.Revision
	acc.merge(req)
	if changed || acc.Revision != before {
		if err := a.save(id, acc, time.Unix(now, 0)); err != nil {
			return recordsResponse{}, err
		}
	}
	return acc.changes(req, before), nil
}

// check — помилка, якщо пристрій від'єднано.
func (acc *account) check(device string) error {
	for _, removed := range acc.Removed {
		if removed.ID == device {
			return removedError(removed.Mark)
		}
	}
	return nil
}

// touch додає пристрій або оновлює його назву й час. true — є що зберегти.
func (acc *account) touch(device, name string, now int64) (bool, error) {
	if err := acc.check(device); err != nil {
		return false, err
	}
	i := slices.IndexFunc(acc.Devices, func(d Device) bool { return d.ID == device })
	if i < 0 {
		if len(acc.Devices) >= maxDevices {
			return false, errBusy
		}
		acc.Devices = append(acc.Devices, Device{ID: device, Name: name, AddedAt: now, SeenAt: now})
		return true, nil
	}
	d := &acc.Devices[i]
	changed := now-d.SeenAt >= int64(seenStep/time.Second)
	if changed {
		d.SeenAt = now
	}
	if name != "" && name != d.Name {
		d.Name = name
		changed = true
	}
	return changed, nil
}

func (acc *account) merge(req recordsRequest) {
	revision := acc.Revision + 1
	changed := false
	if req.Cleared.At > acc.Cleared.At {
		acc.Cleared = req.Cleared
		acc.Records = slices.DeleteFunc(acc.Records, func(e savedRecord) bool {
			return e.At <= req.Cleared.At
		})
		changed = true
	}
	for _, record := range req.Records {
		if record.At <= acc.Cleared.At {
			continue
		}
		i := slices.IndexFunc(acc.Records, func(e savedRecord) bool { return e.ID == record.ID })
		switch {
		case i < 0:
			acc.Records = append(acc.Records, savedRecord{record, revision})
		case record.At > acc.Records[i].At:
			acc.Records[i] = savedRecord{record, revision}
		default:
			continue
		}
		changed = true
	}
	if !changed {
		return
	}
	acc.Revision = revision
	slices.SortStableFunc(acc.Records, func(x, y savedRecord) int { return int(y.At - x.At) })
	acc.Records = acc.Records[:min(len(acc.Records), historyLimit)]
	size := 0
	for i, e := range acc.Records {
		if size += len(e.Blob); size > maxAccount {
			acc.Records = acc.Records[:i]
			break
		}
	}
}

// changes — усе після since, крім щойно отриманого від самого пристрою.
func (acc *account) changes(req recordsRequest, before int64) recordsResponse {
	since := req.Since
	if req.CreatedAt != acc.CreatedAt || since > acc.Revision {
		// Дані сервера втрачено або відновлено зі старої копії.
		since = 0
	}
	res := recordsResponse{CreatedAt: acc.CreatedAt, Revision: acc.Revision, Cleared: acc.Cleared, Records: []Record{}}
	for _, e := range acc.Records {
		if e.Revision > since && e.Revision <= before {
			res.Records = append(res.Records, e.Record)
		}
	}
	return res
}

// Check — чи може пристрій діяти від імені акаунта. Акаунта може ще не бути.
func (a *Accounts) Check(id, device string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	acc, err := a.load(id)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return acc.check(device)
}

func (a *Accounts) Devices(id, device string) ([]Device, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	acc, err := a.load(id)
	if errors.Is(err, errNotFound) {
		return []Device{}, nil
	}
	if err != nil {
		return nil, err
	}
	if err := acc.check(device); err != nil {
		return nil, err
	}
	return acc.Devices, nil
}

// Remove від'єднує пристрій target. Разом з останнім зникає й акаунт.
func (a *Accounts) Remove(id, device, target, mark string, now time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	acc, err := a.load(id)
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := acc.check(device); err != nil {
		return err
	}
	left := slices.DeleteFunc(slices.Clone(acc.Devices), func(d Device) bool { return d.ID == target })
	if len(left) == len(acc.Devices) {
		return nil
	}
	if len(left) == 0 {
		return a.delete(id)
	}
	acc.Devices = left
	acc.Removed = append(acc.Removed, Removal{target, mark})
	acc.Removed = acc.Removed[max(0, len(acc.Removed)-maxRemoved):]
	return a.save(id, acc, now)
}
