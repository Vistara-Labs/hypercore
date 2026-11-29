package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	pb "vistara-node/pkg/api/runtimepb"
)

const requestTimeout = 2 * time.Minute

// streamTimeout bounds a streamed exec, which carries long commands such as a
// test shard. Other requests keep requestTimeout.
const streamTimeout = 60 * time.Minute

func matches(header, token string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(header), []byte("Bearer "+token)) == 1
}

func grpcServer(s *Service, token string) *grpc.Server {
	server := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		vals := metadata.ValueFromIncomingContext(ctx, "authorization")
		if len(vals) != 1 || !matches(vals[0], token) {
			return nil, status.Error(codes.Unauthenticated, "authentication required")
		}
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		v, err := handler(ctx, req)
		if err != nil {
			return nil, publicError(err)
		}
		return v, nil
	}))
	pb.RegisterRuntimeServer(server, s)
	return server
}

func httpError(w http.ResponseWriter, err error) {
	s := status.Convert(publicError(err))
	code := map[codes.Code]int{codes.InvalidArgument: 400, codes.Unauthenticated: 401, codes.NotFound: 404, codes.FailedPrecondition: 409, codes.ResourceExhausted: 413, codes.Unimplemented: 501, codes.DeadlineExceeded: 504, codes.Canceled: 408}[s.Code()]
	if code == 0 {
		code = 500
	}
	http.Error(w, s.Message(), code)
}

func jsonResponse(w http.ResponseWriter, code int, m proto.Message) {
	data, err := (protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}).Marshal(m)
	if err != nil {
		httpError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

// streamExec answers POST /v1/vms/{id}/exec?stream=1 with newline-delimited
// JSON: {"stdout":"<base64>"} for each chunk the guest writes, then one final
// {"exit_code":N,"stderr":"<base64>"} or {"error":"..."} line. A non-200
// status is only possible before the first chunk.
func streamExec(w http.ResponseWriter, r *http.Request, s *Service, req *pb.Command) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		httpError(w, status.Error(codes.Internal, "streaming unsupported"))
		return
	}
	sw := &ndjsonStdout{w: w, f: flusher}
	code, stderr, err := s.ExecStream(r.Context(), req, sw)
	if err != nil && !sw.started {
		httpError(w, err)
		return
	}
	sw.start()
	enc := json.NewEncoder(w)
	if err != nil {
		_ = enc.Encode(map[string]string{"error": status.Convert(publicError(err)).Message()})
	} else {
		_ = enc.Encode(map[string]any{"exit_code": code, "stderr": stderr})
	}
	flusher.Flush()
}

type ndjsonStdout struct {
	w       http.ResponseWriter
	f       http.Flusher
	started bool
}

func (n *ndjsonStdout) start() {
	if !n.started {
		n.w.Header().Set("Content-Type", "application/x-ndjson")
		n.w.WriteHeader(200)
		n.started = true
	}
}

func (n *ndjsonStdout) Write(p []byte) (int, error) {
	n.start()
	line, err := json.Marshal(map[string][]byte{"stdout": p})
	if err != nil {
		return 0, err
	}
	if _, err := n.w.Write(append(line, '\n')); err != nil {
		return 0, err
	}
	n.f.Flush()
	return len(p), nil
}

func body(w http.ResponseWriter, r *http.Request, max int64) ([]byte, error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			return nil, status.Error(codes.ResourceExhausted, "request body too large")
		}
		return nil, status.Error(codes.InvalidArgument, "invalid request body")
	}
	return data, nil
}

func Handler(s *Service, token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/groups", func(w http.ResponseWriter, r *http.Request) {
		data, err := body(w, r, 1024)
		if err != nil {
			httpError(w, err)
			return
		}
		req := &pb.GroupRequest{}
		if protojson.Unmarshal(data, req) != nil {
			httpError(w, status.Error(codes.InvalidArgument, "invalid group request"))
			return
		}
		result, err := s.CreateGroup(r.Context(), req)
		if err != nil {
			httpError(w, err)
			return
		}
		jsonResponse(w, 201, result)
	})
	mux.HandleFunc("POST /v1/vms", func(w http.ResponseWriter, r *http.Request) {
		data, err := body(w, r, 1024)
		if err != nil {
			httpError(w, err)
			return
		}
		req := &pb.CreateRequest{}
		if len(data) > 0 && protojson.Unmarshal(data, req) != nil {
			httpError(w, status.Error(codes.InvalidArgument, "invalid create request"))
			return
		}
		out, err := s.Create(r.Context(), req)
		if err != nil {
			httpError(w, err)
			return
		}
		jsonResponse(w, 201, out)
	})
	mux.HandleFunc("GET /v1/vms", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.List(r.Context(), &pb.Empty{})
		if err != nil {
			httpError(w, err)
			return
		}
		jsonResponse(w, 200, out)
	})
	mux.HandleFunc("DELETE /v1/vms/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, err := s.Delete(r.Context(), &pb.VM{Id: r.PathValue("id")})
		if err != nil {
			httpError(w, err)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /v1/vms/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		data, err := body(w, r, 256<<10)
		if err != nil {
			httpError(w, err)
			return
		}
		var req pb.Command
		if protojson.Unmarshal(data, &req) != nil || req.Id != "" {
			httpError(w, status.Error(codes.InvalidArgument, "expected an argv array"))
			return
		}
		req.Id = r.PathValue("id")
		if r.URL.Query().Get("stream") == "1" {
			streamExec(w, r, s, &req)
			return
		}
		out, err := s.Exec(r.Context(), &req)
		if err != nil {
			httpError(w, err)
			return
		}
		jsonResponse(w, 200, out)
	})
	mux.HandleFunc("GET /v1/vms/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		out, err := s.ReadFile(r.Context(), &pb.FilePath{Id: r.PathValue("id"), Path: r.URL.Query().Get("path")})
		if err != nil {
			httpError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(out.Data)
	})
	mux.HandleFunc("PUT /v1/vms/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		data, err := body(w, r, maxBytes)
		if err != nil {
			httpError(w, err)
			return
		}
		_, err = s.WriteFile(r.Context(), &pb.FileWrite{Id: r.PathValue("id"), Path: r.URL.Query().Get("path"), Data: data})
		if err != nil {
			httpError(w, err)
			return
		}
		w.WriteHeader(204)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if len(r.Header.Values("Authorization")) != 1 || !matches(r.Header.Get("Authorization"), token) {
			httpError(w, status.Error(codes.Unauthenticated, "authentication required"))
			return
		}
		limit := requestTimeout
		if r.Method == http.MethodPost && r.URL.Query().Get("stream") == "1" && strings.HasSuffix(r.URL.Path, "/exec") {
			limit = streamTimeout
			// The server's write timeout covers ordinary requests; extend it for this response only.
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(streamTimeout + 5*time.Second))
		}
		ctx, cancel := context.WithTimeout(r.Context(), limit)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func ReadToken(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("token must be a private regular file (0600 or stricter)")
	}
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if len(data) > 1024 || len(token) < 32 || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("token must contain 32 or more non-whitespace characters")
	}
	return token, nil
}

func Serve(ctx context.Context, s *Service, token string, httpPort, grpcPort uint16) error {
	if token == "" || httpPort == grpcPort {
		return errors.New("provide a token and two distinct ports")
	}
	httpListener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", httpPort))
	if err != nil {
		return err
	}
	defer httpListener.Close()
	grpcListener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", grpcPort))
	if err != nil {
		return err
	}
	defer grpcListener.Close()
	httpServer := &http.Server{Handler: Handler(s, token), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: requestTimeout + 5*time.Second, IdleTimeout: 30 * time.Second}
	grpc := grpcServer(s, token)
	done := make(chan error, 2)
	go func() { done <- httpServer.Serve(httpListener) }()
	go func() { done <- grpc.Serve(grpcListener) }()
	select {
	case <-ctx.Done():
	case err = <-done:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdown)
	grpc.Stop()
	return err
}
