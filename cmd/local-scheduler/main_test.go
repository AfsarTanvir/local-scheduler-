package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// With runMainEnv set the test binary is the scheduler itself, so a test can
// start the real main(), signal it and watch it exit.
const runMainEnv = "LOCAL_SCHEDULER_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

// Shutdown while an assistant answer is pending and a client holds a
// connection open: the answer is given up at once, a running job still gets
// to finish, and no new job starts.
func TestShutdownWithPendingAssistantAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs SIGTERM")
	}
	// For things that should happen right away; long, because a race build on
	// a busy machine takes many seconds just to start.
	const wait = 60 * time.Second
	client := &http.Client{Timeout: wait}

	// The AI provider never answers; it reports when its caller gives up.
	asked, gaveUp := make(chan struct{}, 1), make(chan struct{}, 1)
	testOver := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		json.NewDecoder(r.Body).Decode(&body) // a gone caller is noticed only after the body is read
		asked <- struct{}{}
		select {
		case <-r.Context().Done():
			gaveUp <- struct{}{}
		case <-testOver:
		}
	}))
	defer provider.Close()

	// The target answers the slow job only when told to, others at once.
	slowStarted, finishSlow := make(chan struct{}, 1), make(chan struct{})
	oftenRan := make(chan struct{}, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/slow" {
			select {
			case oftenRan <- struct{}{}:
			default:
			}
			return
		}
		slowStarted <- struct{}{}
		select {
		case <-finishSlow:
		case <-testOver:
		}
	}))
	defer target.Close()
	defer close(testOver) // runs before the servers close, which wait for their handlers

	addr := freeAddr(t)
	dbPath := filepath.Join(t.TempDir(), "scheduler.db")
	var log bytes.Buffer
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), runMainEnv+"=1", "LISTEN_ADDR="+addr, "DB_PATH="+dbPath, "API_KEY=", "LOCAL_DEV=",
		"BLOCK_PRIVATE_TARGETS=", "ALLOWED_TARGET_HOSTS=", "ADMIN_EMAIL=",
		"RATE_LIMIT_PER_MINUTE=", "RUNS_KEEP_DAYS=", "STATS_KEEP_DAYS=",
		"AI_PROVIDER=gemini", "AI_API_KEY=fake", "AI_MODEL=fake", "AI_BASE_URL="+provider.URL, "AI_REQUESTS_PER_MINUTE=")
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var exitErr error
	go func() { exitErr = cmd.Wait(); close(exited) }()
	defer func() {
		cmd.Process.Kill()
		<-exited // the log is safe to read only now
		if t.Failed() {
			t.Logf("scheduler log:\n%s", log.String())
		}
	}()
	waitFor := func(what string, c <-chan struct{}) {
		t.Helper()
		select {
		case <-c:
		case <-exited:
			t.Fatalf("the scheduler exited before: %s", what)
		case <-time.After(wait):
			t.Fatalf("not within %s: %s", wait, what)
		}
	}

	base := "http://" + addr
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if res, err := client.Get(base + "/health"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case <-exited:
			t.Fatal("the scheduler exited at the start")
		default:
		}
		if time.Since(start) > wait {
			t.Fatal("the scheduler did not start")
		}
	}
	create := func(name, schedule string) string {
		t.Helper()
		var j job.Job
		post(t, client, base+"/jobs", fmt.Sprintf(`{"name":%q,"schedule":%q,"type":"http","http":{"url":"%s/%s"},"retries":0,"timeoutSeconds":300}`,
			name, schedule, target.URL, name), http.StatusCreated, &j)
		return j.ID
	}

	often := create("often", "@every 1s")
	slow := create("slow", "0 0 1 1 *")
	post(t, client, base+"/jobs/"+slow+"/run", "", http.StatusAccepted, nil)
	waitFor("the slow job starts", slowStarted)
	waitFor("the repeating job runs", oftenRan)
	answer := make(chan string, 1)
	go func() {
		res, err := client.Post(base+"/assistant", "application/json", strings.NewReader(`{"messages":[{"role":"user","text":"q"}]}`))
		if err != nil {
			answer <- err.Error()
			return
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		answer <- fmt.Sprintf("%d %s", res.StatusCode, b)
	}()
	waitFor("the assistant asks the provider", asked)
	// A connection with no request on it, like the spare one a browser
	// opens, makes the API take its whole 5 seconds to close.
	idle, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	// Connections are accepted in order: an answer on a newer one means the
	// server knows about the idle one.
	fresh := &http.Client{Timeout: wait, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := fresh.Get(base + "/health")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	signaled := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor("the pending assistant answer is given up", gaveUp)
	stopped := time.Now()
	if took := stopped.Sub(signaled); took > httpShutdownTimeout-time.Second {
		t.Errorf("the pending answer was given up only after %s", took)
	}
	if got := <-answer; !strings.HasPrefix(got, "503 ") || !strings.Contains(got, "shutting_down") {
		t.Errorf("the asker got: %s", got)
	}

	// Long enough for the job that runs every second to start again, while
	// the API is still closing.
	select {
	case <-exited:
		t.Fatal("the scheduler exited without waiting for the running job")
	case <-time.After(4 * time.Second):
	}

	close(finishSlow)
	select {
	case <-exited:
	case <-time.After(wait):
		t.Fatalf("still running %s after the last job finished", wait)
	}
	if exitErr != nil {
		t.Errorf("exit: %v", exitErr)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if runs, err := st.Runs(slow, 10); err != nil || len(runs) != 1 || runs[0].Status != job.StatusSuccess {
		t.Errorf("the job running at shutdown should have finished: %+v, %v", runs, err)
	}
	runs, err := st.Runs(often, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		// One second of slack, for a run that was just starting.
		if late := r.StartedAt.Sub(stopped); late > time.Second {
			t.Errorf("a new run started %s after shutdown began", late)
		}
	}
	if j, err := st.Get(often); err != nil || !j.Enabled || j.Running || j.NextRunAt == nil {
		t.Errorf("the repeating job should go on after a restart: %+v, %v", j, err)
	}
}

// freeAddr returns a loopback address nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// post sends JSON, checks the status and decodes the answer into out.
func post(t *testing.T, client *http.Client, url, body string, want int, out any) {
	t.Helper()
	res, err := client.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != want {
		t.Fatalf("POST %s: %s", url, res.Status)
	}
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
}
