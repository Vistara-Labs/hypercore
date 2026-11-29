package cluster

import (
	"context"
	"encoding/json"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"net/http"

	pb "vistara-node/pkg/proto/cluster"

	log "github.com/sirupsen/logrus"
	"google.golang.org/grpc"
)

type server struct {
	pb.UnimplementedClusterServiceServer
	logger *log.Logger
	agent  *Agent
}

func (s *server) Spawn(_ context.Context, req *pb.VmSpawnRequest) (*pb.VmSpawnResponse, error) {
	s.logger.Info("Received spawn request")

	return s.agent.SpawnRequest(req)
}

func (s *server) Stop(_ context.Context, req *pb.VmStopRequest) (*pb.Node, error) {
	s.logger.Info("Received stop request")

	return s.agent.StopRequest(req)
}

func (s *server) List(_ context.Context, _ *pb.VmQueryRequest) (*pb.NodesStateResponse, error) {
	s.logger.Info("Received list request")

	return s.agent.nodeStates(), nil
}

func (s *server) Logs(ctx context.Context, req *pb.VmLogsRequest) (*pb.VmLogsResponse, error) {
	s.logger.Info("Received logs request")

	return s.agent.logsRequest(ctx, req.GetId())
}

func writeResponse(w http.ResponseWriter, response interface{}, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		if err := json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}); err != nil {
			panic(err)
		}

		return
	}
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(map[string]any{"response": response}); err != nil {
		panic(err)
	}
}

func NewServer(logger *log.Logger, agent *Agent) (*http.ServeMux, *grpc.Server) {
	var opts []grpc.ServerOption
	if agent.placement != nil {
		opts = append(opts, grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			values := metadata.ValueFromIncomingContext(ctx, "authorization")
			if len(values) != 1 || !agent.placement.allowed(values[0]) {
				return nil, status.Error(codes.Unauthenticated, "authentication required")
			}
			return next(ctx, req)
		}))
	}
	grpcServer := grpc.NewServer(opts...)
	server := &server{
		logger: logger,
		agent:  agent,
	}

	pb.RegisterClusterServiceServer(grpcServer, server)

	mux := http.NewServeMux()
	mux.HandleFunc("/spawn", func(w http.ResponseWriter, r *http.Request) {
		var request pb.VmSpawnRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			writeResponse(w, nil, err)

			return
		}
		response, err := server.Spawn(context.Background(), &request)
		writeResponse(w, response, err)
	})
	mux.HandleFunc("/stop", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		response, err := server.Stop(context.Background(), &pb.VmStopRequest{Id: id})
		writeResponse(w, response, err)
	})
	mux.HandleFunc("/list", func(w http.ResponseWriter, _ *http.Request) {
		response, err := server.List(context.Background(), nil)
		writeResponse(w, response, err)
	})
	mux.HandleFunc("/logs", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		logs, err := readWorkloadLog(workloadLogDir, id)
		writeResponse(w, string(logs), err)
	})

	if agent.placement != nil {
		agent.registerGroups(mux)
		guarded := http.NewServeMux()
		guarded.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if !localAddress(r.RemoteAddr) || !agent.placement.allowed(r.Header.Get("Authorization")) {
				http.Error(w, "authentication required", 401)
				return
			}
			mux.ServeHTTP(w, r)
		})
		return guarded, grpcServer
	}
	return mux, grpcServer
}
