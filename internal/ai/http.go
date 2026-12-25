package ai

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
)

// postJSON sends one request and returns the status and body. The key goes
// in a header, so it never shows up in URLs or logs.
func postJSON(ctx context.Context, client *http.Client, provider, url string, headers map[string]string, body []byte) (int, []byte, error) {
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		hr.Header.Set(k, v)
	}
	res, err := client.Do(hr)
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w", provider, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("%s: %w", provider, err)
	}
	return res.StatusCode, raw, nil
}
