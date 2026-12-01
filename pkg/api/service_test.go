package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	pb "vistara-node/pkg/api/runtimepb"
)

// Keep the fake limited to the exact guest scripts under test and a disposable
// file. Never execute general client commands on the host in this fixture.
type testBackend struct{ id, dir, pool string }

func (b *testBackend) Create(_ context.Context, req CreateOptions) (string, error) {
	b.pool = req.Pool
	b.id = uuid.NewString()
	return b.id, nil
}
func (b *testBackend) List(context.Context) ([]string, error) {
	if b.id == "" {
		return []string{}, nil
	}
	return []string{b.id}, nil
}
func (b *testBackend) Delete(_ context.Context, id string) error {
	if id != b.id {
		return status.Error(codes.NotFound, "VM not found")
	}
	b.id = ""
	return nil
}

func (b *testBackend) Exec(ctx context.Context, id string, argv []string, data []byte) (*pb.CommandResult, error) {
	if id != b.id {
		return nil, status.Error(codes.NotFound, "VM not found")
	}
	if len(argv) == 2 && argv[0] == "echo" {
		return &pb.CommandResult{Stdout: []byte(argv[1] + "\n")}, nil
	}
	if len(argv) < 5 || argv[0] != "/bin/sh" || argv[1] != "-c" || (argv[3] != "write-file" && argv[3] != "read-file") || filepath.Dir(argv[4]) != b.dir {
		return nil, status.Error(codes.InvalidArgument, "unsupported fixture argv")
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Stdin = bytes.NewReader(data)
	err := cmd.Run()
	if err != nil && cmd.ProcessState == nil {
		return nil, err
	}
	return &pb.CommandResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), ExitCode: uint32(cmd.ProcessState.ExitCode())}, nil
}

func randomToken(t *testing.T) string {
	t.Helper()
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(k[:])
}

func TestHTTPGuestOperations(t *testing.T) {
	back := &testBackend{dir: t.TempDir()}
	token := randomToken(t)
	server := httptest.NewServer(Handler(&Service{Backend: back}, token))
	defer server.Close()
	request := func(method, path, auth string, body []byte, want int) []byte {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("%s %s = %d, want %d, response %s", method, path, resp.StatusCode, want, out)
		}
		return out
	}
	request("POST", "/v1/vms", "", nil, 401)
	request("POST", "/v1/vms", token, []byte(`{"kernel":"/tmp/invalid"}`), 400)
	request("POST", "/v1/vms", token, nil, 201)
	base := "/v1/vms/" + back.id
	request("POST", base+"/exec", token, []byte(`{"argv":["echo","marker"]}`), 200)
	request("POST", base+"/exec", token, []byte(`{"argv":[]}`), 400)
	target := base + "/files?path=" + back.dir + "/file%20%27%24%28%29"
	content := []byte{0, 1, 2, 255, 10}
	request("PUT", target, token, content, 204)
	if got := request("GET", target, token, nil, 200); !bytes.Equal(got, content) {
		t.Fatalf("unexpected file bytes %x", got)
	}
	request("PUT", target, token, make([]byte, maxBytes+1), 413)
	request("PUT", target, token, nil, 204)
	if got := request("GET", target, token, nil, 200); len(got) != 0 {
		t.Fatal("empty replacement was not empty")
	}
	request("GET", base+"/files?path=relative", token, nil, 400)
	request("DELETE", base, token, nil, 204)
	request("GET", target, token, nil, 404)
}

func TestGRPCAuthentication(t *testing.T) {
	token := randomToken(t)
	l := bufconn.Listen(1 << 20)
	srv := grpcServer(&Service{Backend: &testBackend{dir: t.TempDir()}}, token)
	go srv.Serve(l)
	defer srv.Stop()
	conn, err := grpc.NewClient("passthrough:///buf", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return l.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewRuntimeClient(conn)
	ctx := context.Background()
	if _, err := client.Create(ctx, &pb.CreateRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unexpected auth result: %v", err)
	}
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	out, err := client.Create(ctx, &pb.CreateRequest{})
	if err != nil || out.GetId() == "" {
		t.Fatalf("create failed: %v", err)
	}
	result, err := client.Exec(ctx, &pb.Command{Id: out.Id, Argv: []string{"echo", "marker"}})
	if err != nil || string(result.GetStdout()) != "marker\n" {
		t.Fatalf("unexpected result: %v %v", result, err)
	}
}

func TestLimits(t *testing.T) {
	b := boundedOutput{}
	p := bytes.Repeat([]byte{'x'}, maxBytes+100)
	n, err := io.Copy(&b, strings.NewReader(string(p)))
	if err != nil || n != int64(len(p)) || b.buf.Len() != maxBytes || !b.overflow {
		t.Fatal("output ceiling bypassed")
	}
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte(randomToken(t)), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadToken(file); err == nil {
		t.Fatal("readable token file accepted")
	}
}

func TestRestorePoolSelection(t *testing.T) {
	backend := &testBackend{}
	s := Service{Backend: backend, RestorePool: "prepared"}
	for _, name := range []string{"other", "../prepared", "/var/lib/hypercore/pools/prepared"} {
		_, err := s.Create(context.Background(), &pb.CreateRequest{RestorePool: name})
		if status.Code(err) != codes.PermissionDenied || backend.id != "" {
			t.Fatalf("unapproved pool reached backend: %v", err)
		}
	}
	_, err := s.Create(context.Background(), &pb.CreateRequest{RestorePool: "prepared"})
	if err != nil || backend.pool != "prepared" {
		t.Fatalf("prepared pool not selected: %v", err)
	}
	_, err = s.Create(context.Background(), &pb.CreateRequest{})
	if err != nil || backend.pool != "" {
		t.Fatalf("cold selection changed: %v", err)
	}
}
