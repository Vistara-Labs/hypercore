package testrun

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// Guests is what the runner needs from the /v1 API.
type Guests interface {
	Create(ctx context.Context, pool string) (string, error)
	Exec(ctx context.Context, id string, argv []string) (stdout []byte, code int, err error)
	ExecStream(ctx context.Context, id string, argv []string, line func(string)) (code int, err error)
	Delete(ctx context.Context, id string) error
}

// Client talks to `hypercore api` over HTTP.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// NewClient reads the bearer token from a file that only its owner can read.
func NewClient(base, tokenFile string) (*Client, error) {
	st, err := os.Stat(tokenFile)
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("token file must not be readable by group or others (mode %o)", st.Mode().Perm())
	}
	data, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return nil, errors.New("token file is empty")
	}
	return &Client{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{}}, nil
}

func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return resp, nil
}

// Create leases a guest from the named warm pool.
func (c *Client) Create(ctx context.Context, pool string) (string, error) {
	resp, err := c.do(ctx, "POST", "/v1/vms", map[string]string{"restore_pool": pool})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct{ ID string }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.ID == "" {
		return "", errors.New("create returned no VM id")
	}
	return out.ID, nil
}

// Exec runs argv and returns its stdout and exit code.
func (c *Client) Exec(ctx context.Context, id string, argv []string) ([]byte, int, error) {
	resp, err := c.do(ctx, "POST", "/v1/vms/"+id+"/exec", map[string][]string{"argv": argv})
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	var out struct {
		Stdout   []byte `json:"stdout"`
		ExitCode int    `json:"exit_code"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, 0, err
	}
	return out.Stdout, out.ExitCode, nil
}

// ExecStream runs argv with streamed stdout, calling line for each complete line.
func (c *Client) ExecStream(ctx context.Context, id string, argv []string, line func(string)) (int, error) {
	resp, err := c.do(ctx, "POST", "/v1/vms/"+id+"/exec?stream=1", map[string][]string{"argv": argv})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return readStream(resp.Body, line)
}

func readStream(r io.Reader, line func(string)) (int, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	var pending []byte
	for sc.Scan() {
		var msg struct {
			Stdout   []byte `json:"stdout"`
			ExitCode *int   `json:"exit_code"`
			Error    string `json:"error"`
		}
		if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
			return 0, fmt.Errorf("bad stream record: %w", err)
		}
		if msg.Error != "" {
			return 0, errors.New(msg.Error)
		}
		if msg.ExitCode != nil {
			if len(pending) > 0 {
				line(string(pending))
			}
			return *msg.ExitCode, nil
		}
		pending = append(pending, msg.Stdout...)
		for {
			i := bytes.IndexByte(pending, '\n')
			if i < 0 {
				break
			}
			line(string(pending[:i]))
			pending = pending[i+1:]
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("stream ended without an exit status")
}

// Delete destroys a guest.
func (c *Client) Delete(ctx context.Context, id string) error {
	resp, err := c.do(ctx, "DELETE", "/v1/vms/"+id, nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}
