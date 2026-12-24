package runner

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/AfsarTanvir/local-scheduler-/internal/job"
)

// runHTTP sends the job's request. Any 2xx response is a success, once its
// whole body has arrived. The timeout comes from ctx, so the default client
// is fine here.
func runHTTP(ctx context.Context, j job.Job, status *int) (string, error) {
	t := j.HTTP
	req, err := http.NewRequestWithContext(ctx, t.Method, t.URL, strings.NewReader(t.Body))
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "local-scheduler")
	for k, v := range t.Headers {
		req.Header.Set(k, v)
	}
	// Set after the job's own headers, so a job cannot fake them.
	info, _ := job.RunInfoFrom(ctx)
	signRequest(req, j.ID, j.Code, info.RunID, info.Secrets, t.Body, time.Now())

	if err := CheckURL(req.URL); err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	*status = resp.StatusCode

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxOutput))
		return resp.Status + "\n" + string(body), fmt.Errorf("unexpected status %s", resp.Status)
	}
	// Read to the end but keep only the start: the target may still be
	// working while it sends the body, and hanging up could stop it. If the
	// timeout or a lost connection cuts the body off, the work may not be done.
	body := &limitedBuffer{limit: maxOutput}
	_, err = io.Copy(body, resp.Body)
	output := resp.Status + "\n" + body.buf.String()
	if err != nil {
		return output, fmt.Errorf("reading the response: %w", err)
	}
	return output, nil
}
