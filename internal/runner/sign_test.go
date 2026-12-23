package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
)

func TestSignedRequest(t *testing.T) {
	got := make(chan *http.Request, 1)
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		got <- r
	}))
	defer srv.Close()

	j := httpJob(srv.URL)
	j.ID, j.Code = "job1", "invoice:42"
	j.HTTP.Method, j.HTTP.Body = "POST", `{"id":42}`
	// A job cannot fake the scheduler's headers.
	j.HTTP.Headers = map[string]string{HeaderRun: "999", HeaderSignature: "v1=fake"}
	ctx := job.WithRunInfo(context.Background(), job.RunInfo{RunID: 7, Secrets: []string{"new", "old"}})
	if run := Run(ctx, j); run.Status != job.StatusSuccess {
		t.Fatalf("run failed: %+v", run)
	}
	r := <-got
	if r.Header.Get(HeaderJob) != "job1" || r.Header.Get(HeaderCode) != "invoice:42" || r.Header.Get(HeaderRun) != "7" {
		t.Fatalf("headers: %v", r.Header)
	}
	now := time.Now()
	for _, secret := range []string{"new", "old"} {
		if !Verify(secret, r.Header, body, now, 5*time.Minute) {
			t.Errorf("signature with %q does not verify: %v", secret, r.Header.Get(HeaderSignature))
		}
	}
	if Verify("other", r.Header, body, now, 5*time.Minute) {
		t.Error("wrong secret verified")
	}
	if Verify("new", r.Header, body+" ", now, 5*time.Minute) {
		t.Error("changed body verified")
	}
	if Verify("new", r.Header, body, now.Add(10*time.Minute), 5*time.Minute) {
		t.Error("old timestamp verified")
	}
	h := r.Header.Clone()
	h.Set(HeaderRun, "8")
	if Verify("new", h, body, now, 5*time.Minute) {
		t.Error("changed run id verified")
	}
}

func TestSignKnownValue(t *testing.T) {
	// Same value as Python: hmac.new(b"secret", b'1700000000.5.{"a":1}', hashlib.sha256).hexdigest()
	// Receivers in other languages can test against it.
	if got := Sign("secret", 1700000000, 5, `{"a":1}`); got != "65681b23b2228d869a2288891cf8b4fd700e014283d2c4141ac585d035deb421" {
		t.Fatalf("Sign = %s", got)
	}
}
