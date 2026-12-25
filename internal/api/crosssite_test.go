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
		name, method, site, origin, header, auth string
		refused                                  bool
	}{
		{"a program", "POST", "", "", "", "", false},
		{"the dashboard", "POST", "same-origin", own, "dashboard", "", false},
		{"the dashboard over plain http, behind a proxy that changes Host", "POST", "", "http://192.168.1.5:5173", "dashboard", "", false},
		{"another site", "POST", "cross-site", other, "", "", true},
		{"another port of this machine", "POST", "same-site", "http://localhost:3000", "", "", true},
		{"another site, no Sec-Fetch-Site", "POST", "", other, "", "", true},
		{"a sandboxed page", "POST", "", "null", "", "", true},
		{"reading", "GET", "cross-site", other, "", "", false},
		{"with a key", "POST", "cross-site", other, "", "Bearer s3cret", false},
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
				for k, v := range map[string]string{"Sec-Fetch-Site": tt.site, "Origin": tt.origin, csrfHeader: tt.header, "Authorization": tt.auth} {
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

// Another website must not log the browser in to an account of its choice:
// what the person then saves there would belong to someone else.
func TestLoginFromAnotherSite(t *testing.T) {
	h, _ := usersServer(t)
	for _, tt := range []struct {
		origin, header string
		want           int
	}{
		{"https://other.example", "", http.StatusForbidden},
		{"http://localhost:8080", "dashboard", http.StatusOK},
		{"", "", http.StatusOK}, // a program
	} {
		req := httptest.NewRequest("POST", "/login", strings.NewReader(`{"email":"owner@example.com","password":"correct horse battery"}`))
		if tt.origin != "" {
			req.Header.Set("Origin", tt.origin)
		}
		if tt.header != "" {
			req.Header.Set(csrfHeader, tt.header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tt.want || (tt.want != http.StatusOK && len(rec.Result().Cookies()) != 0) {
			t.Errorf("%+v: %d %v", tt, rec.Code, rec.Result().Cookies())
		}
	}
}
