package cluster

import (
	"crypto/tls"
	"errors"

	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
)

type ServiceProxy struct {
	bindHost          string // Configured before starting listener goroutines.
	mu                sync.RWMutex
	logger            *log.Logger
	tlsConfig         *TLSConfig
	proxiedPortMap    map[uint32]struct{}
	serviceIDPortMaps map[string]map[uint32]string
	owned             map[string]map[uint32]string
	remoteTLS         map[string]*http.Transport
}
type TLSConfig struct{ CertFile, KeyFile string }

func NewServiceProxy(logger *log.Logger, tlsConfig *TLSConfig) (*ServiceProxy, error) {
	return &ServiceProxy{logger: logger, tlsConfig: tlsConfig, proxiedPortMap: make(map[uint32]struct{}), serviceIDPortMaps: make(map[string]map[uint32]string), owned: make(map[string]map[uint32]string), remoteTLS: make(map[string]*http.Transport)}, nil
}

func (s *ServiceProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		http.Error(w, "missing listener", http.StatusServiceUnavailable)
		return
	}
	_, portText, err := net.SplitHostPort(local.String())
	port, parseErr := strconv.ParseUint(portText, 10, 16)
	host, _, ok := strings.Cut(r.Host, ".")
	if err != nil || parseErr != nil || !ok {
		http.NotFound(w, r)
		return
	}
	s.mu.RLock()
	ports, reserved := s.owned[host]
	if !reserved {
		ports = s.serviceIDPortMaps[host]
	}
	addr := ports[uint32(port)]
	remoteTLS := s.remoteTLS[host]
	s.mu.RUnlock()
	if addr == "" {
		http.NotFound(w, r)
		return
	}
	scheme := "http"
	if remoteTLS != nil {
		scheme = "https"
	}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: scheme, Host: addr})
	if remoteTLS != nil {
		proxy.Transport = remoteTLS
	}
	proxy.ServeHTTP(w, r)
}

func (s *ServiceProxy) listenLocked(port uint32) error {
	if port == 0 || port > 65535 {
		return errors.New("invalid listener port")
	}
	if _, exists := s.proxiedPortMap[port]; exists {
		return nil
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(s.bindHost, strconv.Itoa(int(port))))
	if err != nil {
		return err
	}
	s.proxiedPortMap[port] = struct{}{}
	go func() {
		var err error
		if s.tlsConfig != nil {
			err = http.ServeTLS(listener, s, s.tlsConfig.CertFile, s.tlsConfig.KeyFile)
		} else {
			err = http.Serve(listener, s)
		}
		if err != nil && s.logger != nil {
			s.logger.Errorf("workload proxy stopped: %v", err)
		}
		s.mu.Lock()
		delete(s.proxiedPortMap, port)
		s.mu.Unlock()
	}()
	return nil
}

func (s *ServiceProxy) Register(port uint32, id, addr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, owned := s.owned[id]; owned {
		return nil
	}
	if err := s.listenLocked(port); err != nil {
		return err
	}
	if s.serviceIDPortMaps[id] == nil {
		s.serviceIDPortMaps[id] = make(map[uint32]string)
	}
	s.serviceIDPortMaps[id][port] = addr
	return nil
}

// publishOwned routes an ingress-owned hostname independently of peer broadcasts.
// The caller supplies addresses derived from the selected member or local runtime.
func (s *ServiceProxy) publishOwned(id string, ports map[uint32]string) error {
	return s.publishRoute(id, ports, "")
}

func (s *ServiceProxy) publishRoute(id string, ports map[uint32]string, tlsName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for port := range ports {
		if err := s.listenLocked(port); err != nil {
			return err
		}
	}
	if old := s.remoteTLS[id]; old != nil {
		old.CloseIdleConnections()
		delete(s.remoteTLS, id)
	}
	if tlsName != "" {
		s.remoteTLS[id] = &http.Transport{TLSClientConfig: &tls.Config{ServerName: tlsName, MinVersion: tls.VersionTLS12}}
	}
	s.owned[id] = ports
	delete(s.serviceIDPortMaps, id)
	return nil
}

func (s *ServiceProxy) forgetOwned(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.remoteTLS[id]; old != nil {
		old.CloseIdleConnections()
		delete(s.remoteTLS, id)
	}
	s.owned[id] = nil
}
