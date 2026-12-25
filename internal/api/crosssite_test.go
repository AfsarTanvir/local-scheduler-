package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AfsarTanvir/local-scheduler-/internal/scheduler"
)

// Without a key every request counts as the admin, so a website open in a
// browser on the same machine must not be able to send changes.
func TestKeylessChangesFromOtherSites(t *testing.T) {
	const other, own = "https://other.example", "http://localhost:8080"
	tests := []struct {
		name, method, site, origin, auth string
		refused                          bool
	}{
		{"a program", "POST", "", "", "", false},
		{"the dashboard", "POST", "same-origin", own, "", false},
		{"the dashboard through a dev proxy", "POST", "same-origin", "http://localhost:5173", "", false},
		{"the dashboard, no Sec-Fetch-Site", "POST", "", own, "", false},
		{"another site", "POST", "cross-site", other, "", true},
		{"another port of this machine", "POST", "same-site", "http://localhost:3000", "", true},
		{"another site, no Sec-Fetch-Site", "POST", "", other, "", true},
		{"a sandboxed page", "POST", "", "null", "", true},
		{"reading", "GET", "cross-site", other, "", false},
		{"with a key", "POST", "cross-site", other, "Bearer s3cret", false},
	}
	for _, open := range []bool{true, false} { // no API_KEY; API_KEY with LOCAL_DEV
		st := openStore(t)
		apiKey, path := "", "/jobs"
		if !open {
			apiKey, path = "s3cret", "/schedules"
		}
		srv := New(st, scheduler.New(st, fakeRun), false, apiKey)
		srv.LocalDev = !open
		h := srv.Handler()
		for _, tt := range tests {
			if (tt.auth != "" || tt.method == "GET") && open == (tt.auth != "") {
				continue // no key to send, or no keyless route to read
			}
			t.Run(path+" "+tt.name, func(t *testing.T) {
				req := httptest.NewRequest(tt.method, own+path, strings.NewReader(`{}`))
				req.RemoteAddr = "127.0.0.1:5555"
				// What a browser may send to another site without asking first.
				req.Header.Set("Content-Type", "text/plain")
				for k, v := range map[string]string{"Sec-Fetch-Site": tt.site, "Origin": tt.origin, "Authorization": tt.auth} {
					if v != "" {
						req.Header.Set(k, v)
					}
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if tt.refused {
					if rec.Code != http.StatusForbidden || errorCode(t, rec) != "csrf" {
						t.Errorf("not refused: %d %s", rec.Code, rec.Body)
					}
				} else if rec.Code == http.StatusForbidden || rec.Code == http.StatusUnauthorized {
					t.Errorf("refused: %d %s", rec.Code, rec.Body)
				}
			})
		}
	}
}
