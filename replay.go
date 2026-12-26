package main

import "time"

const (
	// proofAge — скільки підпис лишається чинним: час запиту може і
	// відставати від сервера, і випереджати його на maxClockSkew.
	proofAge = 2 * maxClockSkew
	// maxProofs — скільки підписів пам'ятати в одному поколінні.
	maxProofs = 100_000
)

// seenRequests пам'ятає підписи виконаних запитів. Без HTTPS їх видно в
// мережі, і хтось міг би надіслати чужу паузу ще раз.
//
// Поколінь два, тож кожен підпис пам'ятається щонайменше proofAge, а пам'ять
// не росте. Доступ до них захищає м'ютекс кімнат.
type seenRequests struct {
	since         int64
	current, last map[string]struct{}
}

func newSeenRequests() *seenRequests { return &seenRequests{current: map[string]struct{}{}} }

// repeated запам'ятовує підпис. true — такий запит уже був.
func (s *seenRequests) repeated(proof string, now int64) bool {
	if proof == "" {
		return false
	}
	if now-s.since > (proofAge+time.Second).Milliseconds() || len(s.current) >= maxProofs {
		s.since, s.last, s.current = now, s.current, map[string]struct{}{}
	}
	_, current := s.current[proof]
	_, last := s.last[proof]
	s.current[proof] = struct{}{}
	return current || last
}
