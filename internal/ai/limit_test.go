package ai

import (
	"context"
	"errors"
	"testing"
	"time"
)

type countProvider struct{ n int }

func (c *countProvider) Name() string { return "count" }
func (c *countProvider) Send(context.Context, Request) (Message, error) {
	c.n++
	return Message{Role: RoleModel, Text: "ok"}, nil
}

// inWindow is the most turns in any one minute.
func inWindow(turns []time.Time) int {
	most := 0
	for i := range turns {
		n := 0
		for _, t := range turns[i:] {
			if t.Sub(turns[i]) < time.Minute {
				n++
			}
		}
		most = max(most, n)
	}
	return most
}

func TestLimitedNeverMoreThanPerMinute(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := Limited(&countProvider{}, 5).(*limited)
	l.now = func() time.Time { return now }
	var turns []time.Time
	for range 5 {
		turns = append(turns, l.reserve(0))
	}
	for i, tt := range turns {
		if !tt.Equal(now) {
			t.Fatalf("turn %d of the first 5 waits until %v", i, tt)
		}
	}
	// The 6th waits a full minute after the 1st; so do the next ones.
	for range 7 {
		turns = append(turns, l.reserve(0))
	}
	if !turns[5].Equal(now.Add(time.Minute)) || !turns[10].Equal(now.Add(2*time.Minute)) {
		t.Fatalf("turns: %v", turns)
	}
	if n := inWindow(turns); n > 5 {
		t.Fatalf("%d turns in one minute", n)
	}
	// After two quiet minutes, the old turns no longer count.
	now = now.Add(5 * time.Minute)
	if tt := l.reserve(0); !tt.Equal(now) {
		t.Fatalf("after a pause: %v", tt)
	}
}

func TestLimitedRefusesWhenTurnIsPastDeadline(t *testing.T) {
	c := &countProvider{}
	p := Limited(c, 1).(*limited)
	if _, err := p.Send(context.Background(), Request{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	for range 10 {
		if _, err := p.Send(ctx, Request{}); !errors.Is(err, ErrBusy) {
			t.Fatalf("got %v, want ErrBusy", err)
		}
	}
	if time.Since(start) > 100*time.Millisecond || c.n != 1 {
		t.Fatalf("should refuse at once: %v, %d sent", time.Since(start), c.n)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.turns) != 1 {
		t.Fatalf("refused turns were not given back: %d booked", len(p.turns))
	}
}

func TestLimitedCancelGivesTurnBack(t *testing.T) {
	p := Limited(&countProvider{}, 1).(*limited)
	p.Send(context.Background(), Request{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := p.Send(ctx, Request{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.turns) != 1 {
		t.Fatalf("%d booked", len(p.turns))
	}
}

// busyOnce answers ErrBusy the first time.
type busyOnce struct{ n int }

func (b *busyOnce) Name() string { return "busy" }
func (b *busyOnce) Send(context.Context, Request) (Message, error) {
	b.n++
	if b.n == 1 {
		return Message{}, ErrBusy
	}
	return Message{Role: RoleModel, Text: "ok"}, nil
}

func TestLimitedRetriesBusy(t *testing.T) {
	for _, perMinute := range []int{60, 0} { // with a limit the retry takes a turn; 0 still retries
		b := &busyOnce{}
		p := Limited(b, perMinute).(*limited)
		p.retryWait = time.Millisecond
		if m, err := p.Send(context.Background(), Request{}); err != nil || m.Text != "ok" || b.n != 2 {
			t.Fatalf("perMinute %d: %+v %v %d", perMinute, m, err, b.n)
		}
		if perMinute > 0 && len(p.turns) != 2 {
			t.Fatalf("retry did not take a turn: %d", len(p.turns))
		}
	}
}

func TestLimitedAdmit(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l := Limited(&countProvider{}, 5).(*limited)
	l.now = func() time.Time { return now }
	done, ok := l.Admit(3, 90*time.Second)
	if !ok {
		t.Fatal("first question refused")
	}
	if _, ok := l.Admit(3, 90*time.Second); ok {
		t.Fatal("second question admitted while the first runs (5 a minute: one at a time)")
	}
	done()
	done() // twice is harmless
	if l.inFlight != 0 {
		t.Fatalf("in flight %d", l.inFlight)
	}
	// 3 of this minute's 5 turns used: 2 more now, the 3rd a minute later.
	for range 3 {
		l.reserve(0)
	}
	if _, ok := l.Admit(3, 30*time.Second); ok {
		t.Fatal("admitted though its 3rd turn is a minute away")
	}
	if done, ok := l.Admit(2, 30*time.Second); !ok {
		t.Fatal("2 turns fit now")
	} else {
		done()
	}
	if len(l.turns) != 3 {
		t.Fatalf("Admit booked turns: %d", len(l.turns))
	}
	if done, ok := Limited(&countProvider{}, 0).(*limited).Admit(3, 0); !ok || done == nil {
		t.Fatal("no limit: always admitted")
	}
	// 20 a minute: 4 questions at once.
	l20 := Limited(&countProvider{}, 20).(*limited)
	n := 0
	for range 10 {
		if _, ok := l20.Admit(3, time.Minute); ok {
			n++
		}
	}
	if n != 4 {
		t.Fatalf("20 a minute admitted %d at once", n)
	}
	// 10 a minute allows 2 at once, but only if the turns of both fit: with
	// 6 of this minute's turns used, the first needs 3 of the 4 left, so a
	// second can't count on them too.
	l10 := Limited(&countProvider{}, 10).(*limited)
	l10.now = func() time.Time { return now }
	for range 6 {
		l10.reserve(0)
	}
	if _, ok := l10.Admit(3, 30*time.Second); !ok {
		t.Fatal("first refused")
	}
	if _, ok := l10.Admit(3, 30*time.Second); ok {
		t.Fatal("second admitted on the same free turns")
	}
}
