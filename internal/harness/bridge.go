package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

var bridgeClient = http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// PostBridge sends a binding or activity report to the execution's private
// bridge. Only activity reports requesting control need a reply.
func PostBridge(ctx context.Context, url string, timeout time.Duration, payload, reply any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := bridgeClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("bridge request rejected with HTTP %d", resp.StatusCode)
	}
	if reply != nil {
		return json.NewDecoder(resp.Body).Decode(reply)
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}
