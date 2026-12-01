package hypercore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/distribution/reference"
	toml "github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
	"vistara-node/internal/warmpool"
	"vistara-node/pkg/api"
	"vistara-node/pkg/containerd"
	"vistara-node/pkg/defaults"
	"vistara-node/pkg/models"
)

// Only operators select the host paths and VM resources. Clients create the
// same configured template and may address only API-owned microVMs.
func APICommand() *cobra.Command {
	var hac, socket, tokenFile, restorePool, warmPool string
	var httpPort, grpcPort uint16
	cmd := &cobra.Command{Use: "api", Short: "Serve the single-node microVM API on loopback", Args: cobra.NoArgs}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		token, err := api.ReadToken(tokenFile)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(hac)
		if err != nil {
			return err
		}
		var cfg HacConfig
		if err := toml.Unmarshal(data, &cfg); err != nil {
			return err
		}
		hw := cfg.Hardware
		ref, err := reference.ParseNormalizedNamed(hw.Ref)
		if err != nil {
			return fmt.Errorf("invalid workload image: %w", err)
		}
		if _, ok := ref.(reference.Digested); !ok {
			return errors.New("pin the workload image by digest")
		}
		if hw.Cores <= 0 || hw.Memory <= 0 || hw.Interface == "" {
			return errors.New("set hardware cores, memory and interface in hac.toml")
		}
		for _, file := range []string{hw.Kernel, hw.Drive} {
			info, err := os.Stat(file)
			if !filepath.IsAbs(file) || err != nil || !info.Mode().IsRegular() {
				return errors.New("kernel and drive must point to existing absolute regular files")
			}
		}
		repo, err := containerd.NewMicroVMRepository(&containerd.Config{SocketPath: socket, ContainerNamespace: "hypercore-runtime-v1"})
		if err != nil {
			return err
		}
		runtime := api.NewRuntime(repo, hw.Ref, models.MicroVMSpec{Provider: "firecracker", Kernel: hw.Kernel, RootfsPath: hw.Drive, HostNetDev: hw.Interface, VCPU: hw.Cores, MemoryInMb: hw.Memory})
		var backend api.Backend = runtime
		if warmPool != "" {
			if warmPool == restorePool {
				return errors.New("--warm-pool and --restore-pool must differ")
			}
			sock, err := WarmSocket(warmPool)
			if err != nil {
				return err
			}
			warmRepo, err := containerd.NewMicroVMRepository(&containerd.Config{SocketPath: socket, ContainerNamespace: WarmNamespace(warmPool)})
			if err != nil {
				return err
			}
			leased := api.NewRuntime(warmRepo, hw.Ref, models.MicroVMSpec{})
			wb := &api.WarmBackend{Inner: runtime, Pool: warmPool, Leaser: warmpool.Client{Socket: sock}, Exec_: leased.ExecLeased, ExecStream_: leased.ExecLeasedStream, Egress_: leased.SetEgressLeased}
			defer func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				wb.ReleaseAll(ctx)
			}()
			backend = wb
		}
		ctx, cancel := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
		defer cancel()
		if err := api.Serve(ctx, &api.Service{Backend: backend, RestorePool: restorePool, WarmPool: warmPool}, token, httpPort, grpcPort); err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	}
	cmd.Flags().StringVar(&hac, "hac", defaults.HACFile, "Server-owned VM template")
	cmd.Flags().StringVar(&restorePool, "restore-pool", "", "Allow requests to consume a prepared Firecracker donor in this pool")
	cmd.Flags().StringVar(&warmPool, "warm-pool", "", "Serve creates for this pool name by leasing from the running `hypercore warm serve --pool NAME` supervisor")
	cmd.Flags().StringVar(&socket, "containerd-socket", defaults.ContainerdSocket, "Containerd Unix socket")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "Private bearer-token file")
	cmd.Flags().Uint16Var(&httpPort, "http-port", 8002, "Local HTTP port")
	cmd.Flags().Uint16Var(&grpcPort, "grpc-port", 8003, "Local gRPC port")
	return cmd
}
