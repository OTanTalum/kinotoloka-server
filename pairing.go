package main

import (
	"sync"
	"time"
)

const (
	pairingAge  = 5 * time.Minute
	maxPairings = 1000
	maxAnswer   = 4 << 10
)

// Claim — новий пристрій, який набрав код. На PublicKey (X25519) старий
// пристрій зашифрує ключ акаунта, тож сервер його не побачить.
type Claim struct {
	PublicKey string `json:"publicKey"`
	Name      string `json:"name"`
}

type pairing struct {
	account string
	expires time.Time
	claim   *Claim
	answer  *string
}

// Pairings — чинні коди додавання пристроїв. Живуть лише в пам'яті.
type Pairings struct {
	mu   sync.Mutex
	open map[string]*pairing
}

func newPairings() *Pairings { return &Pairings{open: map[string]*pairing{}} }

func (p *Pairings) prune(now time.Time) {
	for code, item := range p.open {
		if !now.Before(item.expires) {
			delete(p.open, code)
		}
	}
}

// Create видає код. Попередній код того самого акаунта більше не діє.
func (p *Pairings) Create(account string, now time.Time) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prune(now)
	for code, item := range p.open {
		if item.account == account {
			delete(p.open, code)
		}
	}
	if len(p.open) >= maxPairings {
		return "", errBusy
	}
	code, err := shortCode(func(code string) bool { return p.open[code] != nil })
	if err != nil {
		return "", err
	}
	p.open[code] = &pairing{account: account, expires: now.Add(pairingAge)}
	return code, nil
}

func (p *Pairings) find(code string, now time.Time) (*pairing, error) {
	p.prune(now)
	if item := p.open[code]; item != nil {
		return item, nil
	}
	return nil, errNotFound
}

// own — код саме цього акаунта.
func (p *Pairings) own(code, account string, now time.Time) (*pairing, error) {
	item, err := p.find(code, now)
	if err == nil && item.account != account {
		return nil, errNotFound
	}
	return item, err
}

// Claimed — хто набрав код; nil — ще ніхто.
func (p *Pairings) Claimed(code, account string, now time.Time) (*Claim, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.own(code, account, now)
	if err != nil {
		return nil, err
	}
	return item.claim, nil
}

// Claim закріплює код за першим, хто його набрав.
func (p *Pairings) Claim(code string, claim Claim, now time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.find(code, now)
	if err != nil {
		return err
	}
	if item.claim != nil && item.claim.PublicKey != claim.PublicKey {
		return errTaken
	}
	item.claim = &claim
	return nil
}

// Answer передає зашифрований ключ акаунта; порожня відповідь — відмова.
func (p *Pairings) Answer(code, account, publicKey, answer string, now time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.own(code, account, now)
	if err != nil {
		return err
	}
	if item.claim == nil || item.claim.PublicKey != publicKey || item.answer != nil {
		return errTaken
	}
	item.answer = &answer
	return nil
}

func (p *Pairings) Cancel(code, account string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// Уже дану відповідь новий пристрій ще має забрати.
	if item, err := p.own(code, account, now); err == nil && item.answer == nil {
		delete(p.open, code)
	}
}

// Result — відповідь для нового пристрою; nil — старий ще думає.
func (p *Pairings) Result(code, publicKey string, now time.Time) (*string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	item, err := p.find(code, now)
	if err != nil {
		return nil, err
	}
	if item.claim == nil || item.claim.PublicKey != publicKey {
		return nil, errNotFound
	}
	return item.answer, nil
}
