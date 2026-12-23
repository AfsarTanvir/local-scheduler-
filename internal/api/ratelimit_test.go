package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
)

func TestLimiterRefills(t *testing.T) {
	l := newLimiter(60) // one a second
	now := time.Now()
	for i := range 60 {
		if ok, _ := l.allow("a", now); !ok {
			t.Fatalf("request %d refused within the burst", i)
		}
	}
	ok, wait := l.allow("a", now)
	if ok || wait <= 0 || wait > time.Second {
		t.Fatalf("61st: ok=%v wait=%s", ok, wait)
	}
	if ok, _ := l.allow("b", now); !ok {
		t.Fatal("another caller was limited")
	}
	if ok, _ := l.allow("a", now.Add(time.Second)); !ok {
		t.Fatal("no refill after a second")
	}
	if ok, _ := (*limiter)(nil).allow("a", now); !ok {
		t.Fatal("nil limiter should allow")
	}
}

func TestRateLimitedAnswer(t *testing.T) {
	st := openStore(t)
	s := New(st, scheduler.New(st, fakeRun), false, "")
	s.SetRateLimit(3)
	h := s.Handler()
	for i := range 3 {
		if rec := do(t, h, "GET", "/jobs", ""); rec.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
	}
	rec := do(t, h, "GET", "/jobs", "")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || errorCode(t, rec) != "rate_limited" {
		t.Fatalf("4th: %d %v", rec.Code, rec.Header())
	}
	if rec := do(t, h, "GET", "/health", ""); rec.Code != http.StatusOK {
		t.Fatal("health should not be limited")
	}
}

func TestBlockedTargetRefusedAtCreate(t *testing.T) {
	h := newTestServer(t)
	rec := do(t, h, "POST", "/jobs", `{"name":"x","runAt":"2099-01-01T00:00:00Z","type":"http","http":{"url":"http://169.254.169.254/latest/meta-data/"}}`)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "target_blocked" {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "POST", "/schedules", `{"name":"x","fireAt":"2099-01-01T00:00:00Z","url":"http://169.254.169.254/"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("schedule: got %d %s", rec.Code, rec.Body)
	}
}
