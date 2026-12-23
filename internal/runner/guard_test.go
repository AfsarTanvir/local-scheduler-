package runner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
)

func withPolicy(t *testing.T, p Policy) {
	t.Helper()
	old := policy
	SetPolicy(p)
	t.Cleanup(func() { SetPolicy(old) })
}

func TestMetadataAlwaysBlocked(t *testing.T) {
	for _, u := range []string{"http://169.254.169.254/latest/meta-data/", "http://[fe80::1]/", "http://0.0.0.0:8080/"} {
		run := Run(context.Background(), httpJob(u))
		if run.Status != job.StatusFailed || !strings.Contains(run.Error, "not allowed") {
			t.Errorf("%s: %+v", u, run)
		}
	}
}

func TestRedirectToMetadataBlocked(t *testing.T) {
	srv := httptest.NewServer(http.RedirectHandler("http://169.254.169.254/latest/meta-data/", http.StatusFound))
	defer srv.Close()
	run := Run(context.Background(), httpJob(srv.URL))
	if run.Status != job.StatusFailed || !strings.Contains(run.Error, "not allowed") {
		t.Fatalf("redirect followed: %+v", run)
	}
}

func TestNameResolvingToBlockedAddress(t *testing.T) {
	// localhost resolves to 127.0.0.1: allowed by default, refused with BlockPrivate.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	byName := "http://localhost:" + u.Port()
	if run := Run(context.Background(), httpJob(byName)); run.Status != job.StatusSuccess {
		t.Fatalf("localhost by default: %+v", run)
	}
	withPolicy(t, Policy{BlockPrivate: true})
	run := Run(context.Background(), httpJob(byName))
	if run.Status != job.StatusFailed || !strings.Contains(run.Error, "loopback or private") {
		t.Fatalf("localhost with BlockPrivate: %+v", run)
	}
}

func TestAllowedHosts(t *testing.T) {
	withPolicy(t, Policy{AllowedHosts: []string{"api.example.com", ".corp.test"}})
	for host, ok := range map[string]bool{
		"api.example.com": true, "API.example.com": true, "evil.example.com": false,
		"corp.test": true, "a.b.corp.test": true, "notcorp.test": false,
	} {
		err := CheckURL(&url.URL{Scheme: "http", Host: host})
		if (err == nil) != ok {
			t.Errorf("%s: err %v, want allowed %v", host, err, ok)
		}
		if err != nil && !errors.Is(err, ErrBlocked) {
			t.Errorf("%s: %v is not ErrBlocked", host, err)
		}
	}
}

func TestShellTimeoutKillsBackgroundChildren(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups are Unix only")
	}
	marker := t.TempDir() + "/still-running"
	j := shellJob("(sleep 3; touch " + marker + ") & sleep 30")
	j.TimeoutSeconds = 1
	run := Run(context.Background(), j)
	if run.Status != job.StatusFailed || !strings.Contains(run.Error, "timed out") {
		t.Fatalf("want timeout, got %+v", run)
	}
	time.Sleep(3500 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a background child of the shell survived the timeout")
	}
}
