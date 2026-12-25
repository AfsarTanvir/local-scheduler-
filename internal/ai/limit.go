package ai

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// Limited wraps p so that in no minute more than perMinute requests reach
// it, from all callers together (0: no limit). Free tiers allow only a few
// (Gemini's: 5 a minute for some models), and one question can take several
// requests. A request over the limit waits for its turn; if its turn would
// come after ctx's deadline, it gets ErrBusy at once and gives the turn
// back, so waiting requests can't pile up without end.
//
// A request the provider answers with ErrBusy (overloaded) is tried once
// more, a moment later; the second try takes a turn like any other.
func Limited(p Provider, perMinute int) Provider { return NewLimiter(perMinute).Limit(p) }

// Limiter counts the requests made with one key; see Limited. It holds no
// key itself, so it can be kept while providers come and go.
type Limiter struct {
	perMinute int // 0: no limit
	retryWait time.Duration

	mu       sync.Mutex
	turns    []time.Time // start times of requests in the last minute and waiting ones, oldest first
	inFlight int         // questions admitted and not done
	now      func() time.Time
}

// NewLimiter allows perMinute requests a minute (0: no limit).
func NewLimiter(perMinute int) *Limiter {
	return &Limiter{perMinute: max(perMinute, 0), now: time.Now, retryWait: 2 * time.Second}
}

// Limit returns p limited by l, together with all else l limits.
func (l *Limiter) Limit(p Provider) Provider { return &limited{p: p, Limiter: l} }

type limited struct {
	p Provider
	*Limiter
}

func (l *limited) Name() string { return l.p.Name() }

func (l *limited) Send(ctx context.Context, req Request) (Message, error) {
	if err := l.wait(ctx, 0); err != nil {
		return Message{}, err
	}
	m, err := l.p.Send(ctx, req)
	if errors.Is(err, ErrBusy) {
		if err := l.wait(ctx, l.retryWait); err != nil {
			return Message{}, err
		}
		m, err = l.p.Send(ctx, req)
	}
	return m, err
}

// wait takes a turn no earlier than after, and waits for it.
func (l *Limiter) wait(ctx context.Context, after time.Duration) error {
	turn := l.reserve(after)
	wait := turn.Sub(l.now())
	if wait <= 0 {
		return nil
	}
	if d, ok := ctx.Deadline(); ok && turn.After(d) {
		l.release(turn)
		return ErrBusy
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		l.release(turn)
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// reserve returns the first time, at least after from now, at which fewer
// than perMinute turns fall in the minute before it, and books it.
func (l *Limiter) reserve(after time.Duration) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	turn := l.nextTurn(after)
	if l.perMinute > 0 {
		l.turns = append(l.turns, turn)
		slices.SortFunc(l.turns, func(a, b time.Time) int { return a.Compare(b) })
	}
	return turn
}

// nextTurn finds the turn reserve would book, without booking it. l.mu
// must be held.
func (l *Limiter) nextTurn(after time.Duration) time.Time {
	now := l.now()
	turn := now.Add(after)
	if l.perMinute == 0 {
		return turn
	}
	// Forget turns more than a minute old: they no longer count.
	i := 0
	for i < len(l.turns) && !l.turns[i].After(now.Add(-time.Minute)) {
		i++
	}
	l.turns = l.turns[i:]
	// The turns are sorted. With perMinute of them booked at or after
	// turn-1min, the next free time is a minute after the perMinute-th last.
	for {
		k := 0
		for _, t := range l.turns {
			if t.After(turn.Add(-time.Minute)) {
				k++
			}
		}
		if k < l.perMinute {
			break
		}
		turn = l.turns[len(l.turns)-l.perMinute].Add(time.Minute)
	}
	return turn
}

// release gives back a turn that was not used.
func (l *Limiter) release(turn time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := slices.IndexFunc(l.turns, turn.Equal); i >= 0 {
		l.turns = slices.Delete(l.turns, i, i+1)
	}
}

// Admit lets a question of several requests start if it can likely
// finish: at most one question per 5 requests a minute is in progress (one
// at 5), and its first `turns` requests must all get their turn within
// `within`. Checked and counted under one lock, so questions arriving
// together can't all get in. done must be called when it is answered.
func (l *Limiter) Admit(turns int, within time.Duration) (done func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.perMinute == 0 {
		return func() {}, true
	}
	if l.inFlight >= max(1, l.perMinute/5) {
		return nil, false
	}
	// Book the turns on a copy, to see when the last one would be. The
	// questions already in progress are taken to still need all of theirs,
	// so two questions can't both count on the same free turns.
	saved := l.turns
	l.turns = slices.Clone(saved)
	var last time.Time
	for range turns * (l.inFlight + 1) {
		last = l.nextTurn(0)
		l.turns = append(l.turns, last)
		slices.SortFunc(l.turns, func(a, b time.Time) int { return a.Compare(b) })
	}
	l.turns = saved
	if last.Sub(l.now()) > within {
		return nil, false
	}
	l.inFlight++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			l.inFlight--
			l.mu.Unlock()
		})
	}, true
}
