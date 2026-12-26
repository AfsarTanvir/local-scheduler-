// Command local-scheduler runs the job scheduler and its HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/AfsarTanvir/local-scheduler-/internal/ai"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // embed timezone data, so job timezones work on Windows and in small images

	"github.com/AfsarTanvir/local-scheduler-/internal/api"
	"github.com/AfsarTanvir/local-scheduler-/internal/keybox"
	"github.com/AfsarTanvir/local-scheduler-/internal/runner"
	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
	"github.com/AfsarTanvir/local-scheduler-/internal/store"
)

// How long running jobs and API requests get to finish on shutdown. Both
// start counting at the signal.
const (
	shutdownTimeout     = 30 * time.Second
	httpShutdownTimeout = 5 * time.Second
	// A second signal cancels the running jobs, but not within this time of
	// the first: one Ctrl+C can arrive twice, once from the terminal and once
	// passed on by a process manager.
	repeatSignalGap = time.Second
)

func main() {
	allowShell := os.Getenv("ALLOW_SHELL_JOBS") == "true"
	// First of all: jobs do not get our secrets, and must not find them in
	// /proc either. Also with shell jobs off, as a program that one started
	// earlier may still be running. That one could look before we get here,
	// so the README says to stop such programs.
	if err := runner.HideProcess(); err != nil {
		if allowShell {
			slog.Error("cannot hide the server's secrets from shell jobs", "err", err)
			os.Exit(1)
		}
		slog.Warn("cannot hide the server's secrets from other programs of the same user", "err", err)
	}
	port := getenv("PORT", "8080")
	dbPath := getenv("DB_PATH", filepath.Join("data", "scheduler.db"))
	listenAddr := getenv("LISTEN_ADDR", ":"+port)
	rateLimit := getenvIntOrZero("RATE_LIMIT_PER_MINUTE", 600)
	runner.SetPolicy(runner.Policy{
		AllowShell:   allowShell,
		BlockPrivate: os.Getenv("BLOCK_PRIVATE_TARGETS") == "true",
		AllowedHosts: splitList(os.Getenv("ALLOWED_TARGET_HOSTS")),
	})
	runsKeepDays := getenvInt("RUNS_KEEP_DAYS", 30)
	statsKeepDays := getenvInt("STATS_KEEP_DAYS", 400)
	apiKey := os.Getenv("API_KEY")
	localDev := os.Getenv("LOCAL_DEV") == "true"
	switch {
	case apiKey == "":
		slog.Info("API_KEY is not set: anyone who can reach the API can manage jobs")
	case localDev:
		slog.Warn("LOCAL_DEV=true: requests without a key may create and delete named schedules; never use this on a shared server")
	}
	if allowShell {
		slog.Warn("shell jobs are enabled: anyone who can manage jobs can run commands on this machine")
	}

	st, err := store.Open(dbPath)
	if err != nil {
		slog.Error("cannot open database", "path", dbPath, "err", err)
		os.Exit(1)
	}
	defer st.Close()
	slog.Info("database opened", "path", dbPath)

	// Runs that were in progress when the process last died can't still be
	// running. Mark them failed, so their jobs are free to run again.
	n, err := st.RecoverInterrupted(time.Now())
	if err != nil {
		slog.Error("crash recovery failed", "err", err)
		os.Exit(1)
	}
	if n > 0 {
		slog.Warn("marked runs interrupted by the last shutdown as failed", "count", n)
	}

	// Wire the parts together: the API and the scheduler share one store.
	sched := scheduler.New(st, runner.Run)
	apiServer := api.New(st, sched, allowShell, apiKey)
	apiServer.LocalDev = localDev
	// The assistant is off unless a provider is set. A wrong setting stops
	// the start, rather than failing later in the dashboard.
	assistant, err := ai.New(ai.Config{Provider: os.Getenv("AI_PROVIDER"), APIKey: os.Getenv("AI_API_KEY"), Model: os.Getenv("AI_MODEL"), BaseURL: os.Getenv("AI_BASE_URL")})
	if err != nil {
		slog.Error("AI assistant settings", "err", err)
		os.Exit(1)
	}
	// Requests to the provider a minute, per key: from all who use the
	// server's key together, and for each user's own key. Gemini's free tier
	// allows 5 for some models.
	perMinute := getenvIntOrZero("AI_REQUESTS_PER_MINUTE", 5)
	if perMinute == 1 {
		// A question takes 2 or 3 requests: at 1 a minute it can't
		// finish in the 2 minutes it has.
		slog.Error("AI_REQUESTS_PER_MINUTE must be 0 (no limit) or 2 or more")
		os.Exit(1)
	}
	if assistant != nil {
		apiServer.AI = ai.Limited(assistant, perMinute)
		apiServer.ShareAI = os.Getenv("AI_SHARE_KEY") == "true"
		slog.Info("AI assistant on: names and numbers from this scheduler are sent to the provider", "provider", assistant.Name(),
			"model", os.Getenv("AI_MODEL"), "sharedWithUsers", apiServer.ShareAI)
	}
	if secret := os.Getenv("AI_KEYS_SECRET"); secret != "" {
		// A shell job runs as this program's user. It does not get the secret
		// from us, but could read it where we did, such as an .env file, and
		// with it everyone's keys.
		if allowShell {
			slog.Error("AI_KEYS_SECRET cannot be used with ALLOW_SHELL_JOBS=true: shell jobs could read users' AI keys")
			os.Exit(1)
		}
		box, err := keybox.New(secret)
		if err != nil {
			slog.Error("AI_KEYS_SECRET", "err", err)
			os.Exit(1)
		}
		baseURLs := map[string]string{}
		if base := os.Getenv("AI_BASE_URL"); base != "" {
			if err := ai.CheckBaseURL(base); err != nil {
				slog.Error("AI assistant settings", "err", err)
				os.Exit(1)
			}
			baseURLs[baseURLProvider(os.Getenv("AI_PROVIDER"))] = base
		}
		apiServer.UserAI = api.NewUserAI(box, baseURLs, perMinute)
		slog.Info("dashboard users can save their own AI key, encrypted")
	}
	apiServer.SetRateLimit(rateLimit)
	apiServer.SecureCookies = os.Getenv("SECURE_COOKIES") == "true"
	if email := os.Getenv("ADMIN_EMAIL"); email != "" {
		created, err := api.EnsureOwner(st, email, os.Getenv("ADMIN_PASSWORD"))
		if err != nil {
			slog.Error("cannot create the first dashboard user from ADMIN_EMAIL / ADMIN_PASSWORD", "err", err)
			os.Exit(1)
		}
		if created {
			slog.Info("created dashboard owner; you can unset ADMIN_PASSWORD now", "email", email)
		}
	}
	if localDev && !isLoopback(listenAddr) {
		slog.Info("LOCAL_DEV=true on a network address: requests without a key are let in only from this machine; others need a key or a login", "addr", listenAddr)
	}
	// Requests use reqCtx, canceled when shutdown starts, so a long wait
	// such as an assistant answer ends at once instead of holding up the
	// time running jobs get to finish.
	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
	}

	// ctx is canceled on Ctrl+C (SIGINT) or `docker stop` (SIGTERM).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sched.Start()
	go cleanupLoop(ctx, st, runsKeepDays, statsKeepDays)
	go func() {
		slog.Info("listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("server failed", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down; a second Ctrl+C or SIGTERM cancels the running jobs")
	// hurry ends both waits below. The jobs it cancels are still saved as
	// such, which a plain kill would not do. Until it listens, ctx's handler
	// swallows the signals.
	hurry, hurryUp := context.WithCancelCause(context.Background())
	defer hurryUp(nil)
	time.AfterFunc(repeatSignalGap, func() {
		again := make(chan os.Signal, 1)
		signal.Notify(again, os.Interrupt, syscall.SIGTERM)
		hurryUp(fmt.Errorf("second signal: %s", <-again))
	})

	// Stop starting jobs right away, and let the running ones finish while
	// the API closes. Closing the API first would let new jobs start for as
	// long as one slow client keeps its connection open.
	shutdownCtx, cancel := context.WithTimeout(hurry, shutdownTimeout)
	defer cancel()
	jobsDone := make(chan error, 1)
	go func() { jobsDone <- sched.Stop(shutdownCtx) }()

	cancelRequests()
	httpCtx, cancelHTTP := context.WithTimeout(hurry, httpShutdownTimeout)
	defer cancelHTTP()
	if err := srv.Shutdown(httpCtx); err != nil && hurry.Err() == nil {
		slog.Error("http shutdown failed", "err", err)
	}
	if err := <-jobsDone; err != nil && hurry.Err() == nil {
		slog.Error("scheduler shutdown failed", "err", err)
	}
	slog.Info("stopped")
}

// cleanupLoop deletes old runs and usage rows now and then once a day.
// Each job also keeps at most its 100 newest runs, whatever their age.
func cleanupLoop(ctx context.Context, st store.Store, runsDays, statsDays int) {
	for {
		now := time.Now()
		n, err := st.Cleanup(now.AddDate(0, 0, -runsDays), now.AddDate(0, 0, -statsDays), 1000)
		if err != nil {
			slog.Error("cleanup failed", "err", err)
		} else if n > 0 {
			slog.Info("deleted old runs and usage rows", "rows", n, "runsKeepDays", runsDays, "statsKeepDays", statsDays)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(24 * time.Hour):
		}
	}
}

// getenvInt returns the environment variable key as a positive number, or fallback.
func getenvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		slog.Error("must be a whole number of 1 or more", "var", key, "value", v)
		os.Exit(1)
	}
	return n
}

// getenvIntOrZero is getenvInt that also accepts 0 (off).
func getenvIntOrZero(key string, fallback int) int {
	if os.Getenv(key) == "0" {
		return 0
	}
	return getenvInt(key, fallback)
}

// splitList splits "a, b,c" into its non-empty parts.
func splitList(s string) []string {
	var list []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			list = append(list, p)
		}
	}
	return list
}

// isLoopback reports whether addr ("host:port") listens only on this machine.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// baseURLProvider names the provider whose users' keys go to AI_BASE_URL.
// Only one: a key must never go to another provider's address.
func baseURLProvider(aiProvider string) string {
	if p := strings.ToLower(aiProvider); slices.Contains(ai.Providers, p) {
		return p
	}
	return "gemini"
}

// getenv returns the environment variable key, or fallback when it is not set.
func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
