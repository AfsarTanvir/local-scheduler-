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

// runHTTP sends the job's request. Any 2xx response is a success.
// The timeout comes from ctx, so the default client is fine here.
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

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxOutput))
	output := resp.Status + "\n" + string(body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return output, fmt.Errorf("unexpected status %s", resp.Status)
	}
	return output, nil
}
