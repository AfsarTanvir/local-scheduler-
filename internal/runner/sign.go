package runner

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Headers sent with every HTTP job, so the receiver can tell the call
// really comes from the scheduler and ignore a call it has already handled.
const (
	HeaderJob       = "X-Scheduler-Job"       // job id
	HeaderCode      = "X-Scheduler-Code"      // the job's code, when it has one
	HeaderRun       = "X-Scheduler-Run"       // run id: the same run is never sent twice under another id
	HeaderTimestamp = "X-Scheduler-Timestamp" // Unix seconds when the request was signed
	HeaderSignature = "X-Scheduler-Signature" // "v1=<hex>", or "v1=<hex>,v1=<hex>" during a secret rotation
)

// Sign returns the v1 signature: hex HMAC-SHA256 with the secret over
// "<timestamp>.<run id>.<body>".
func Sign(secret string, timestamp, runID int64, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10) + "." + strconv.FormatInt(runID, 10) + "." + body))
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify checks a request the way a receiver should: a valid signature
// with secret, and a timestamp no further than tolerance from now. It is
// here for tests and as a reference for receivers written in Go.
func Verify(secret string, h http.Header, body string, now time.Time, tolerance time.Duration) bool {
	ts, err := strconv.ParseInt(h.Get(HeaderTimestamp), 10, 64)
	if err != nil {
		return false
	}
	if d := now.Sub(time.Unix(ts, 0)); d > tolerance || d < -tolerance {
		return false
	}
	runID, err := strconv.ParseInt(h.Get(HeaderRun), 10, 64)
	if err != nil {
		return false
	}
	want := Sign(secret, ts, runID, body)
	for _, part := range strings.Split(h.Get(HeaderSignature), ",") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(part), "v1="); ok && hmac.Equal([]byte(v), []byte(want)) {
			return true
		}
	}
	return false
}

// signRequest adds the scheduler headers to req.
func signRequest(req *http.Request, jobID, code string, runID int64, secrets []string, body string, now time.Time) {
	req.Header.Set(HeaderJob, jobID)
	if code != "" {
		req.Header.Set(HeaderCode, code)
	}
	if runID == 0 {
		return
	}
	ts := now.Unix()
	req.Header.Set(HeaderRun, strconv.FormatInt(runID, 10))
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(ts, 10))
	var sigs []string
	for _, s := range secrets {
		if s != "" {
			sigs = append(sigs, "v1="+Sign(s, ts, runID, body))
		}
	}
	if len(sigs) > 0 {
		req.Header.Set(HeaderSignature, strings.Join(sigs, ","))
	}
}
