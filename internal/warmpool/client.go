package warmpool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Client talks to one supervisor's private unix control socket.
type Client struct {
	Socket string
}

func (c Client) do(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", c.Socket)
	}}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("warm %s: %s", path, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// AcquireGroup leases count ready guests in one all-or-nothing checkout.
func (c Client) AcquireGroup(ctx context.Context, count int) ([]Lease, error) {
	body, err := json.Marshal(map[string]int{"count": count})
	if err != nil {
		return nil, err
	}
	out, err := c.do(ctx, http.MethodPost, "acquire-group", body)
	if err != nil {
		return nil, err
	}
	var leases []Lease
	if err := json.Unmarshal(out, &leases); err != nil {
		return nil, err
	}
	if len(leases) != count {
		return nil, fmt.Errorf("warm pool returned %d of %d guests", len(leases), count)
	}
	return leases, nil
}

// Release hands a leased guest back for destruction; it is never reissued.
func (c Client) Release(ctx context.Context, token string) error {
	body, err := json.Marshal(map[string]string{"lease": token})
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPost, "release", body)
	return err
}
