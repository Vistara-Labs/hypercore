package cluster

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/serf/serf"
	log "github.com/sirupsen/logrus"
)

func loopbackMember(t *testing.T, name string, events chan serf.Event) *serf.Serf {
	t.Helper()
	cfg := serf.DefaultConfig()
	cfg.NodeName = name
	cfg.EventCh = events
	cfg.LogOutput = io.Discard
	m := cfg.MemberlistConfig
	m.LogOutput = io.Discard
	m.BindAddr = "127.0.0.1"
	m.AdvertiseAddr = "127.0.0.1"
	m.BindPort = 0
	m.AdvertisePort = 0
	m.ProbeInterval = 150 * time.Millisecond
	m.ProbeTimeout = 50 * time.Millisecond
	m.SuspicionMult = 1
	m.GossipInterval = 50 * time.Millisecond
	s, err := serf.Create(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRecoverySerfChild(t *testing.T) {
	seed := os.Getenv("HYPERCORE_RECOVERY_SERF_TEST_SEED")
	if seed == "" {
		return
	}
	s := loopbackMember(t, "placement", nil)
	defer s.Shutdown()
	if _, err := s.Join([]string{seed}, true); err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(3, "original-listener")
	l, err := net.FileListener(f)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	defer signal.Stop(stop)
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "original") }))
	<-stop
	if err := s.Leave(); err != nil {
		t.Fatal(err)
	}
	l.Close()
}

func TestSerfLossRebindsOriginalURL(t *testing.T) {
	for _, trigger := range []string{"leave", "failure"} {
		t.Run(trigger, func(t *testing.T) {
			events := make(chan serf.Event, 64)
			ingressMember := loopbackMember(t, "ingress", events)
			logger := log.New()
			logger.SetOutput(io.Discard)
			book := new(recoveryTable)

			done := make(chan struct{})
			go func() { dispatchClusterEvents(events, "ingress", book, func(serf.Event) {}); close(done) }()
			defer func() { ingressMember.Shutdown(); close(events); <-done }()
			original, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			address := original.Addr().String()
			file, err := original.(*net.TCPListener).File()
			if err != nil {
				t.Fatal(err)
			}
			proc := exec.Command(os.Args[0], "-test.run=^TestRecoverySerfChild$")
			proc.ExtraFiles = []*os.File{file}
			proc.Env = append(os.Environ(), "HYPERCORE_RECOVERY_SERF_TEST_SEED="+net.JoinHostPort("127.0.0.1", strconv.Itoa(int(ingressMember.LocalMember().Port))))
			if err := proc.Start(); err != nil {
				t.Fatal(err)
			}
			original.Close()
			file.Close()
			defer func() {
				if proc.ProcessState == nil {
					proc.Process.Kill()
					proc.Wait()
				}
			}()
			proxy, _ := NewServiceProxy(logger, nil)
			front := httptest.NewServer(proxy)
			defer front.Close()
			frontAddr := front.Listener.Addr().String()
			_, portText, _ := net.SplitHostPort(frontAddr)
			n, _ := strconv.Atoi(portText)
			port := uint32(n)
			proxy.proxiedPortMap[port] = struct{}{}
			const stable = "persistent"
			if err := proxy.publishOwned(stable, map[uint32]string{port: address}); err != nil {
				t.Fatal(err)
			}
			url := "http://" + stable + ".test.invalid:" + portText + "/work"
			client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", frontAddr)
			}}, Timeout: 8 * time.Second}
			defer client.CloseIdleConnections()
			get := func() string {
				r, e := client.Get(url)
				if e != nil {
					t.Fatal(e)
				}
				defer r.Body.Close()
				data, e := io.ReadAll(r.Body)
				if e != nil {
					t.Fatal(e)
				}
				return string(data)
			}
			if got := get(); got != "original" {
				t.Fatalf("before loss: %q", got)
			}
			starts := 0
			var replacement *httptest.Server
			defer func() {
				if replacement != nil {
					replacement.Close()
				}
			}()
			err = book.remember(stable, "placement", time.Now(), func() (string, error) {
				starts++
				replacement = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "replacement") }))
				return "next", nil
			}, func(string) error {
				return proxy.publishOwned(stable, map[uint32]string{port: replacement.Listener.Addr().String()})
			})
			if err != nil {
				t.Fatal(err)
			}
			if trigger == "failure" {
				if err := proc.Process.Kill(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := proc.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			err = proc.Wait()
			if (trigger == "leave") != (err == nil) {
				t.Fatalf("unexpected child exit for %s: %v", trigger, err)
			}
			limit := time.Now().Add(12 * time.Second)
			for starts == 0 && time.Now().Before(limit) {
				// Staleness cannot trigger in this test. Only events delivered through
				// the production Handler can cause the ingress to replace the workload.
				if err := book.reconcile(time.Now(), time.Hour); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if starts != 1 {
				t.Fatal("real Serf member loss was not handled")
			}
			if got := get(); got != "replacement" {
				t.Fatalf("after loss: %q", got)
			}
		})
	}
}
