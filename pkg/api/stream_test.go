package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	pb "vistara-node/pkg/api/runtimepb"
)

const streamID = "6f1c3d2a-8b4e-4f5a-9c7d-0e1f2a3b4c5d"

// streamStub writes its chunks one at a time and records when each was sent.
type streamStub struct {
	innerStub
	chunks []string
	sent   chan int
}

// deadlineStub reports how long the request context leaves for the exec.
type deadlineStub struct {
	innerStub
	seen func(time.Duration)
}

func (s *deadlineStub) ExecStream(ctx context.Context, _ string, _ []string, w io.Writer) (uint32, []byte, error) {
	if d, ok := ctx.Deadline(); ok {
		s.seen(time.Until(d))
	}
	_, err := io.WriteString(w, "ok\n")
	return 0, nil, err
}

func (s *streamStub) ExecStream(_ context.Context, id string, _ []string, w io.Writer) (uint32, []byte, error) {
	if id != streamID {
		return 0, nil, status.Error(codes.NotFound, "VM not found")
	}
	for i, c := range s.chunks {
		if _, err := io.WriteString(w, c); err != nil {
			return 0, nil, err
		}
		if s.sent != nil {
			s.sent <- i
			<-s.sent // wait until the client has read this chunk
		}
	}
	return 3, []byte("warn"), nil
}

func postStream(t *testing.T, url, token string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", url+"/v1/vms/"+streamID+"/exec?stream=1", strings.NewReader(`{"argv":["/bin/sh","-c","x"]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestExecStreamDeliversChunksBeforeExit(t *testing.T) {
	token := randomToken(t)
	back := &streamStub{chunks: []string{"--- PASS: TestA (0.00s)\n", "--- PASS: TestB (0.00s)\n"}, sent: make(chan int)}
	srv := httptest.NewServer(Handler(&Service{Backend: back}, token))
	defer srv.Close()
	done := make(chan *http.Response)
	go func() { done <- postStream(t, srv.URL, token) }()
	<-back.sent // first chunk written; the command is still running
	resp := <-done
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("status %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	r := bufio.NewReader(resp.Body)
	var chunk struct{ Stdout []byte }
	line, err := r.ReadBytes('\n')
	if err != nil || json.Unmarshal(line, &chunk) != nil || string(chunk.Stdout) != back.chunks[0] {
		t.Fatalf("first chunk %q %v", line, err)
	}
	back.sent <- 0
	<-back.sent
	back.sent <- 1
	line, _ = r.ReadBytes('\n')
	if json.Unmarshal(line, &chunk) != nil || string(chunk.Stdout) != back.chunks[1] {
		t.Fatalf("second chunk %q", line)
	}
	var end struct {
		ExitCode uint32 `json:"exit_code"`
		Stderr   []byte
	}
	line, _ = r.ReadBytes('\n')
	if json.Unmarshal(line, &end) != nil || end.ExitCode != 3 || string(end.Stderr) != "warn" {
		t.Fatalf("final line %q", line)
	}
}

func TestExecStreamCapsOutput(t *testing.T) {
	big := strings.Repeat("x", maxStreamBytes/2+1)
	s := &Service{Backend: &streamStub{chunks: []string{big, big}}}
	var sink strings.Builder
	_, _, err := s.ExecStream(context.Background(), &pb.Command{Id: streamID, Argv: []string{"x"}}, &sink)
	if status.Code(err) != codes.ResourceExhausted || sink.Len() != len(big) {
		t.Fatalf("err %v, wrote %d", err, sink.Len())
	}
}

func TestExecStreamUnsupportedAndInvalid(t *testing.T) {
	s := &Service{Backend: &innerStub{}}
	if _, _, err := s.ExecStream(context.Background(), &pb.Command{Id: streamID, Argv: []string{"x"}}, io.Discard); status.Code(err) != codes.Unimplemented {
		t.Fatalf("non-streaming backend: %v", err)
	}
	if _, _, err := s.ExecStream(context.Background(), &pb.Command{Id: streamID}, io.Discard); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty argv: %v", err)
	}
}

// A streamed exec may outlive the ordinary request timeout; other requests may not.
func TestStreamedExecGetsLongerDeadline(t *testing.T) {
	token := randomToken(t)
	var got time.Duration
	back := &deadlineStub{seen: func(d time.Duration) { got = d }}
	srv := httptest.NewServer(Handler(&Service{Backend: back}, token))
	defer srv.Close()
	resp := postStream(t, srv.URL, token)
	resp.Body.Close()
	if resp.StatusCode != 200 || got < requestTimeout || got > streamTimeout {
		t.Fatalf("status %d, stream deadline %s", resp.StatusCode, got)
	}
}

func TestExecStreamUnsupportedOverHTTPIs501(t *testing.T) {
	token := randomToken(t)
	srv := httptest.NewServer(Handler(&Service{Backend: &innerStub{}}, token))
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/v1/vms/"+streamID+"/exec?stream=1", strings.NewReader(`{"argv":["x"]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status %d, want 501", resp.StatusCode)
	}
}

func TestWarmBackendStreamsLeasedGuests(t *testing.T) {
	inner, leaser := &innerStub{}, &fakeLeaser{ready: 1}
	var routed string
	w := &WarmBackend{Inner: inner, Pool: "warm", Leaser: leaser,
		ExecStream_: func(_ context.Context, id string, _ []string, out io.Writer) (uint32, []byte, error) {
			routed = id
			_, err := io.WriteString(out, "ok")
			return 0, nil, err
		}}
	id, err := w.Create(context.Background(), "warm")
	if err != nil {
		t.Fatal(err)
	}
	var sink strings.Builder
	if _, _, err := w.ExecStream(context.Background(), id, []string{"x"}, &sink); err != nil || routed != id || sink.String() != "ok" {
		t.Fatalf("leased stream: %v routed=%q out=%q", err, routed, sink.String())
	}
	if _, _, err := w.ExecStream(context.Background(), streamID, []string{"x"}, io.Discard); status.Code(err) != codes.Unimplemented {
		t.Fatalf("unleased guest on a non-streaming inner backend: %v", err)
	}
}
