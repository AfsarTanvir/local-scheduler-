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

// wait is for things that should happen right away; long, because a race
// build on a busy machine can take many seconds just to start.
const wait = 60 * time.Second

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

	p := startScheduler(t, "AI_PROVIDER=gemini", "AI_API_KEY=fake", "AI_MODEL=fake", "AI_BASE_URL="+provider.URL, "AI_REQUESTS_PER_MINUTE=")
	create := func(name, schedule string) string { return p.createJob(t, name, schedule, target.URL) }

	often := create("often", "@every 1s")
	slow := create("slow", "0 0 1 1 *")
	p.post(t, "/jobs/"+slow+"/run", "", http.StatusAccepted, nil)
	p.waitFor(t, "the slow job starts", slowStarted)
	p.waitFor(t, "the repeating job runs", oftenRan)
	answer := make(chan string, 1)
	go func() {
		res, err := p.client.Post(p.base+"/assistant", "application/json", strings.NewReader(`{"messages":[{"role":"user","text":"q"}]}`))
		if err != nil {
			answer <- err.Error()
			return
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		answer <- fmt.Sprintf("%d %s", res.StatusCode, b)
	}()
	p.waitFor(t, "the assistant asks the provider", asked)
	// A connection with no request on it, like the spare one a browser
	// opens, makes the API take its whole 5 seconds to close.
	idle, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	// Connections are accepted in order: an answer on a newer one means the
	// server knows about the idle one.
	fresh := &http.Client{Timeout: wait, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := fresh.Get(p.base + "/health")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	signaled := time.Now()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	p.waitFor(t, "the pending assistant answer is given up", gaveUp)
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
	case <-p.exited:
		t.Fatal("the scheduler exited without waiting for the running job")
	case <-time.After(4 * time.Second):
	}

	close(finishSlow)
	select {
	case <-p.exited:
	case <-time.After(wait):
		t.Fatalf("still running %s after the last job finished", wait)
	}
	if p.exitErr != nil {
		t.Errorf("exit: %v", p.exitErr)
	}

	st, err := store.Open(p.dbPath)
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

// A second signal means "do not wait": the running job is canceled at once,
// not after its 30 seconds, and its state is still saved. A repeat right
// after the first is taken for the same Ctrl+C.
func TestSecondSignalCancelsRunningJobs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs SIGTERM")
	}
	started, testOver := make(chan struct{}, 1), make(chan struct{})
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-testOver:
		}
	}))
	defer target.Close()
	defer close(testOver)

	p := startScheduler(t)
	id := p.createJob(t, "slow", "0 0 1 1 *", target.URL)
	p.post(t, "/jobs/"+id+"/run", "", http.StatusAccepted, nil)
	p.waitFor(t, "the job starts", started)

	first := time.Now()
	if err := p.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	// Once the API refuses connections, the first signal has been handled.
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		c, err := net.Dial("tcp", p.addr)
		if err != nil {
			break
		}
		c.Close()
		if time.Since(start) > wait {
			t.Fatal("the API still accepts connections after the first signal")
		}
	}
	// The same Ctrl+C again, passed on by a process manager. On a machine too
	// slow to send it in time it would rightly count as a second signal.
	if time.Since(first) < repeatSignalGap/2 {
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Log("too slow to check a repeated signal")
	}
	select {
	case <-p.exited:
		t.Fatal("the first signal did not wait for the running job")
	case <-time.After(2 * repeatSignalGap):
	}

	second := time.Now()
	if err := p.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	p.waitFor(t, "the scheduler exits", p.exited)
	if took := time.Since(second); took > shutdownTimeout/2 {
		t.Errorf("the second signal took %s to stop the scheduler", took)
	}
	if p.exitErr != nil {
		t.Errorf("exit: %v", p.exitErr)
	}

	st, err := store.Open(p.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if runs, err := st.Runs(id, 10); err != nil || len(runs) != 1 || runs[0].Status != job.StatusFailed || !strings.Contains(runs[0].Error, "shutting down") {
		t.Errorf("the canceled run should be saved: %+v, %v", runs, err)
	}
	if j, err := st.Get(id); err != nil || j.Running || j.NextRunAt == nil {
		t.Errorf("the job should be free for its next run: %+v, %v", j, err)
	}
}

// Shell jobs saved while they were on must not run, or read the server's
// secrets, after a restart with them off.
func TestSavedShellJobAfterTurningOff(t *testing.T) {
	db := filepath.Join(t.TempDir(), "shared.db")
	p := startScheduler(t, "DB_PATH="+db, "ALLOW_SHELL_JOBS=true")
	var j struct{ ID string }
	p.post(t, "/jobs", `{"name":"saved","schedule":"0 0 1 1 *","retries":0,"type":"shell","shell":{"command":"echo ran"}}`, http.StatusCreated, &j)
	if err := p.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	p.waitFor(t, "the scheduler exits", p.exited)

	p = startScheduler(t, "DB_PATH="+db, "AI_KEYS_SECRET=not-a-real-secret-0123456789-0123456789")
	if runtime.GOOS == "linux" && os.Geteuid() != 0 {
		if _, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", p.cmd.Process.Pid)); err == nil {
			t.Error("another program of the same user can read the server's environment")
		}
	}
	p.post(t, "/jobs/"+j.ID+"/run", "", http.StatusAccepted, nil)
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		res, err := p.client.Get(p.base + "/jobs/" + j.ID + "/runs")
		if err != nil {
			t.Fatal(err)
		}
		var runs []job.Run
		err = json.NewDecoder(res.Body).Decode(&runs)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) == 1 && runs[0].Status != job.StatusRunning {
			if runs[0].Status != job.StatusFailed || !strings.Contains(runs[0].Error, "ALLOW_SHELL_JOBS") || runs[0].Output != "" {
				t.Errorf("run: %+v", runs[0])
			}
			return
		}
		if time.Since(start) > wait {
			t.Fatalf("no finished run: %+v", runs)
		}
	}
}

// process is a scheduler running in a child process.
type process struct {
	cmd     *exec.Cmd
	addr    string
	base    string // http://addr
	dbPath  string
	client  *http.Client
	exited  chan struct{}
	exitErr error // set once exited is closed
}

// startScheduler runs main() in a child process with a new database and the
// given extra environment, and waits until its API answers.
func startScheduler(t *testing.T, env ...string) *process {
	t.Helper()
	addr := freeAddr(t)
	p := &process{cmd: exec.Command(os.Args[0]), addr: addr, base: "http://" + addr,
		dbPath: filepath.Join(t.TempDir(), "scheduler.db"), client: &http.Client{Timeout: wait}, exited: make(chan struct{})}
	// Empty values: settings in the developer's shell must not reach it.
	p.cmd.Env = append(os.Environ(), runMainEnv+"=1", "LISTEN_ADDR="+addr, "DB_PATH="+p.dbPath, "API_KEY=", "LOCAL_DEV=", "ALLOW_SHELL_JOBS=",
		"BLOCK_PRIVATE_TARGETS=", "ALLOWED_TARGET_HOSTS=", "ADMIN_EMAIL=", "AI_PROVIDER=", "AI_KEYS_SECRET=", "AI_SHARE_KEY=",
		"RATE_LIMIT_PER_MINUTE=", "RUNS_KEEP_DAYS=", "STATS_KEEP_DAYS=")
	p.cmd.Env = append(p.cmd.Env, env...)
	var log bytes.Buffer
	p.cmd.Stdout, p.cmd.Stderr = &log, &log
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.exitErr = p.cmd.Wait(); close(p.exited) }()
	t.Cleanup(func() {
		p.cmd.Process.Kill()
		<-p.exited // the log is safe to read only now
		if t.Failed() {
			t.Logf("scheduler log:\n%s", log.String())
		}
	})
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if res, err := p.client.Get(p.base + "/health"); err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return p
			}
		}
		select {
		case <-p.exited:
			t.Fatal("the scheduler exited at the start")
		default:
		}
		if time.Since(start) > wait {
			t.Fatal("the scheduler did not start")
		}
	}
}

// waitFor fails the test if c does not fire, or the scheduler exits first.
func (p *process) waitFor(t *testing.T, what string, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
		return
	default:
	}
	exited := p.exited
	if c == exited {
		exited = nil
	}
	select {
	case <-c:
	case <-exited:
		t.Fatalf("the scheduler exited before: %s", what)
	case <-time.After(wait):
		t.Fatalf("not within %s: %s", wait, what)
	}
}

// createJob adds an http job that calls target/<name>, without retries.
func (p *process) createJob(t *testing.T, name, schedule, target string) string {
	t.Helper()
	var j job.Job
	p.post(t, "/jobs", fmt.Sprintf(`{"name":%q,"schedule":%q,"type":"http","http":{"url":"%s/%s"},"retries":0,"timeoutSeconds":300}`,
		name, schedule, target, name), http.StatusCreated, &j)
	return j.ID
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
func (p *process) post(t *testing.T, path, body string, want int, out any) {
	t.Helper()
	res, err := p.client.Post(p.base+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != want {
		t.Fatalf("POST %s: %s", path, res.Status)
	}
	if out != nil {
		if err := json.NewDecoder(res.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
}

// AI_BASE_URL is one provider's address: the server's, or Gemini's as before
// there were others.
func TestBaseURLProvider(t *testing.T) {
	for in, want := range map[string]string{"": "gemini", "off": "gemini", "gemini": "gemini", "Claude": "claude"} {
		if got := baseURLProvider(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}
