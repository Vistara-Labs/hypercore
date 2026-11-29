package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The failed application runs in a distinct process with only an inherited
// loopback listener. The ingress and replacement survive that process's exit.

// remember admits an entry without an initial route, as the recovery tests need.
func (t *recoveryTable) remember(id, node string, now time.Time, ensure func() (string, error), publish func(string) error) error {
	return t.admit(id, node, now, ensure, publish, nil)
}

func TestRecoveryBackendProcess(t *testing.T) {
	if os.Getenv("HYPERCORE_RECOVERY_TEST_CHILD") != "1" {
		return
	}
	f := os.NewFile(3, "original-listener")
	l, err := net.FileListener(f)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "original") }))
}

func TestOriginalURLSurvivesProcessLoss(t *testing.T) {
	for _, trigger := range []string{"leave", "failed", "heartbeat"} {
		t.Run(trigger, func(t *testing.T) {
			original, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			address := original.Addr().String()
			f, err := original.(*net.TCPListener).File()
			if err != nil {
				t.Fatal(err)
			}
			proc := exec.Command(os.Args[0], "-test.run=^TestRecoveryBackendProcess$")
			proc.ExtraFiles = []*os.File{f}
			proc.Env = append(os.Environ(), "HYPERCORE_RECOVERY_TEST_CHILD=1")
			if err := proc.Start(); err != nil {
				t.Fatal(err)
			}
			f.Close()
			original.Close()
			defer func() {
				if proc.ProcessState == nil {
					proc.Process.Kill()
					proc.Wait()
				}
			}()
			proxy, _ := NewServiceProxy(nil, nil)
			ingress := httptest.NewServer(proxy)
			defer ingress.Close()
			_, p, _ := net.SplitHostPort(ingress.Listener.Addr().String())
			n, _ := strconv.Atoi(p)
			port := uint32(n)
			// This test starts a loopback-only listener and uses the production handler.
			proxy.proxiedPortMap[port] = struct{}{}
			const id = "original-workload"
			if err := proxy.publishOwned(id, map[uint32]string{port: address}); err != nil {
				t.Fatal(err)
			}
			url := "http://" + id + ".test.invalid:" + p + "/worker"
			client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", ingress.Listener.Addr().String())
			}}, Timeout: 3 * time.Second}
			defer client.CloseIdleConnections()
			read := func() string {
				r, e := client.Get(url)
				if e != nil {
					t.Fatal(e)
				}
				defer r.Body.Close()
				b, e := io.ReadAll(r.Body)
				if e != nil {
					t.Fatal(e)
				}
				return string(b)
			}
			if got := read(); got != "original" {
				t.Fatalf("before loss: %q", got)
			}
			now := time.Now()
			var book recoveryTable
			var creates, calls, publishes atomic.Int32
			var replacement *httptest.Server
			defer func() {
				if replacement != nil {
					replacement.Close()
				}
			}()
			err = book.remember(id, "placement", now, func() (string, error) {
				if calls.Add(1) == 1 {
					return "", errors.New("temporarily no capacity")
				}
				creates.Add(1)
				replacement = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "replacement") }))
				return "replacement-id", nil
			}, func(backing string) error {
				if backing != "replacement-id" {
					t.Fatalf("unexpected backing: %s", backing)
				}
				if publishes.Add(1) == 1 {
					return errors.New("temporarily unavailable routing")
				}
				return proxy.publishOwned(id, map[uint32]string{port: replacement.Listener.Addr().String()})
			})
			if err != nil {
				t.Fatal(err)
			}
			book.member("unknown", now, true)
			if err = book.reconcile(now, time.Minute); err != nil || calls.Load() != 0 {
				t.Fatal("unknown peer scheduled work")
			}
			if err = proc.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if proc.Wait() == nil {
				t.Fatal("original should have been killed")
			}
			if trigger == "heartbeat" {
				now = now.Add(time.Minute)
			} else {
				book.member("placement", now, true)
				book.member("placement", now, false)
			}
			if err = book.reconcile(now, time.Minute); err == nil {
				t.Fatal("missing transient placement failure")
			}
			if err = book.reconcile(now, time.Minute); err == nil {
				t.Fatal("missing transient publish failure")
			}
			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					book.member("placement", now, true)
					if e := book.reconcile(now, time.Minute); e != nil {
						t.Error(e)
					}
				}()
			}
			wg.Wait()
			if creates.Load() != 1 || calls.Load() != 2 {
				t.Fatalf("duplicate or missing replacement: creates %d, attempts %d", creates.Load(), calls.Load())
			}
			if err = proxy.Register(port, id, "127.0.0.1:1"); err != nil {
				t.Fatal(err)
			}
			if got := read(); got != "replacement" {
				t.Fatalf("original URL after loss: %q", got)
			}
		})
	}
}
