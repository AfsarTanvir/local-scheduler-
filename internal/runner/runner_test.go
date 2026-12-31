package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
)

func httpJob(url string) job.Job {
	return job.Job{
		ID: "test",
		Spec: job.Spec{
			Name:           "test",
			Type:           job.TypeHTTP,
			HTTP:           &job.HTTPTarget{URL: url, Method: "GET"},
			TimeoutSeconds: 5,
		},
	}
}

func TestHTTPSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.Header.Get("X-Token") != "secret" || string(body) != `{"a":1}` {
			t.Errorf("unexpected request: %s %v %s", r.Method, r.Header, body)
		}
		w.Write([]byte("backup done"))
	}))
	defer srv.Close()

	j := httpJob(srv.URL)
	j.HTTP.Method = "POST"
	j.HTTP.Headers = map[string]string{"X-Token": "secret"}
	j.HTTP.Body = `{"a":1}`

	run := Run(context.Background(), j)
	if run.Status != job.StatusSuccess || run.Error != "" {
		t.Fatalf("want success, got %+v", run)
	}
	if !strings.Contains(run.Output, "200 OK") || !strings.Contains(run.Output, "backup done") {
		t.Fatalf("output should contain status and body, got %q", run.Output)
	}
	if run.FinishedAt.Before(run.StartedAt) {
		t.Fatal("FinishedAt is before StartedAt")
	}
}

func TestHTTPErrorStatusFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	run := Run(context.Background(), httpJob(srv.URL))
	if run.Status != job.StatusFailed || !strings.Contains(run.Error, "500") {
		t.Fatalf("want failed with 500, got %+v", run)
	}
}

func TestHTTPTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select { // respond slower than the job's timeout
		case <-time.After(5 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	j := httpJob(srv.URL)
	j.TimeoutSeconds = 1

	start := time.Now()
	run := Run(context.Background(), j)
	if run.Status != job.StatusFailed || run.Error != "timed out after 1s" {
		t.Fatalf("want timeout, got %+v", run)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("timeout did not stop the request, took %s", took)
	}
}

// startsAnswer sends a 200 and the start of a body, then calls rest.
func startsAnswer(t *testing.T, size int, rest func(r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.Repeat("a", size))
		w.(http.Flusher).Flush()
		rest(r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A target may send its 200 first and do the work while the body is open:
// the run is over only when the body is, however much of it is kept.
func TestHTTPTimeoutWhileReadingBody(t *testing.T) {
	for _, size := range []int{10, 3 * maxOutput} {
		t.Run(fmt.Sprint(size, " bytes"), func(t *testing.T) {
			t.Parallel()
			srv := startsAnswer(t, size, func(r *http.Request) { <-r.Context().Done() })
			j := httpJob(srv.URL)
			j.TimeoutSeconds = 3
			run := Run(context.Background(), j)
			if run.Status != job.StatusFailed || run.Error != "timed out after 3s" || run.HTTPStatus != 200 || !strings.Contains(run.Output, "aaaaaaaaaa") {
				t.Fatalf("want a timeout that keeps the output so far, got %+v", run)
			}
		})
	}
}

func TestHTTPConnectionLostWhileReadingBody(t *testing.T) {
	srv := startsAnswer(t, 10, func(*http.Request) { panic(http.ErrAbortHandler) })
	run := Run(context.Background(), httpJob(srv.URL))
	if run.Status != job.StatusFailed || !strings.Contains(run.Error, "reading the response") || !run.Retryable() {
		t.Fatalf("want a failure worth a retry, got %+v", run)
	}
}

func TestHTTPLongBodyIsCut(t *testing.T) {
	srv := startsAnswer(t, 1<<20, func(*http.Request) {})
	run := Run(context.Background(), httpJob(srv.URL))
	if run.Status != job.StatusSuccess || !strings.HasSuffix(run.Output, "\n...(truncated)") || len(run.Output) > maxOutput+20 {
		t.Fatalf("want success with the start of the body, got %s, %q, %d bytes", run.Status, run.Error, len(run.Output))
	}
}

// The runner does not ask for gzip, so a target that labels its answer
// wrongly does not turn finished work into a failure.
func TestHTTPBadGzipIsNotAFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "" {
			t.Errorf("Accept-Encoding: %s", got)
		}
		w.Header().Set("Content-Encoding", "gzip")
		io.WriteString(w, "plain text")
	}))
	defer srv.Close()
	if run := Run(context.Background(), httpJob(srv.URL)); run.Status != job.StatusSuccess || !strings.Contains(run.Output, "plain text") {
		t.Fatalf("got %+v", run)
	}
}

func TestUnreachableURLFails(t *testing.T) {
	run := Run(context.Background(), httpJob("http://127.0.0.1:1/nothing-here"))
	if run.Status != job.StatusFailed || run.Error == "" {
		t.Fatalf("want failure, got %+v", run)
	}
}

func shellJob(command string) job.Job {
	return job.Job{
		ID: "test",
		Spec: job.Spec{
			Name:           "test",
			Type:           job.TypeShell,
			Shell:          &job.ShellTarget{Command: command},
			TimeoutSeconds: 5,
		},
	}
}

func TestMain(m *testing.M) {
	SetPolicy(Policy{AllowShell: true})
	os.Exit(m.Run())
}

// A shell job saved while they were on must not run once they are off.
func TestShellOff(t *testing.T) {
	withPolicy(t, Policy{})
	marker := filepath.Join(t.TempDir(), "ran")
	run := Run(context.Background(), shellJob("echo x > "+marker))
	if run.Status != job.StatusFailed || !strings.Contains(run.Error, "ALLOW_SHELL_JOBS") || run.Retryable() {
		t.Errorf("run: %+v", run)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command ran")
	}
}

func TestShellSuccess(t *testing.T) {
	run := Run(context.Background(), shellJob("echo hello"))
	if run.Status != job.StatusSuccess || strings.TrimSpace(run.Output) != "hello" {
		t.Fatalf("want success with output hello, got %+v", run)
	}
}

func TestShellExitCodeFails(t *testing.T) {
	run := Run(context.Background(), shellJob("echo oops && exit 3"))
	if run.Status != job.StatusFailed || run.Error != "exit status 3" {
		t.Fatalf("want failure with exit status 3, got %+v", run)
	}
	if !strings.Contains(run.Output, "oops") {
		t.Fatalf("output of a failed command should be kept, got %q", run.Output)
	}
}

func TestLimitedBufferKeepsOnlyTheStart(t *testing.T) {
	b := &limitedBuffer{limit: 5}
	for _, chunk := range []string{"abc", "defg", "hij"} {
		if n, err := b.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v; want %d, nil", chunk, n, err, len(chunk))
		}
	}
	if got := b.buf.String(); got != "abcde" {
		t.Fatalf("kept %q, want %q", got, "abcde")
	}
}

func TestShellLargeOutputIsCut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses head and tr")
	}
	// 1 MB of output: only the first maxOutput bytes may be kept.
	run := Run(context.Background(), shellJob(`head -c 1000000 /dev/zero | tr '\0' a`))
	if run.Status != job.StatusSuccess {
		t.Fatalf("want success, got %+v", run.Error)
	}
	want := strings.Repeat("a", maxOutput) + "\n...(truncated)"
	if run.Output != want {
		t.Fatalf("output has %d bytes, want the first %d bytes plus the truncated marker", len(run.Output), maxOutput)
	}
}

func TestShellEnvHasNoServerSecrets(t *testing.T) {
	for _, name := range secretEnv {
		t.Setenv(name, "canary")
	}
	t.Setenv("KEEP_ME", "kept")
	run := Run(context.Background(), shellJob("env"))
	if strings.Contains(run.Output, "canary") || !strings.Contains(run.Output, "KEEP_ME=kept") || !strings.Contains(run.Output, "PATH=") {
		t.Fatalf("a shell job's environment:\n%s", run.Output)
	}
}
