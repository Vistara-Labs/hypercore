package hypercore

import (
	"errors"
	"os"
	"os/signal"
	"syscall"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
	"vistara-node/pkg/hypervisor/firecracker"
	"vistara-node/pkg/models"
)

func SnapshotCommand() *cobra.Command {
	var hac, pool string
	var count int
	var size int64
	cmd := &cobra.Command{Use: "snapshot", Short: "Manage single-use Firecracker snapshots"}
	prep := &cobra.Command{Use: "prepare", Short: "Boot and capture clean, networkless agent slots", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if count < 1 || count > firecracker.MaxPoolSlots {
			return errors.New("invalid snapshot count")
		}
		contents, err := os.ReadFile(hac)
		if err != nil {
			return err
		}
		var config HacConfig
		if err := toml.Unmarshal(contents, &config); err != nil {
			return err
		}
		h := config.Hardware
		spec := models.MicroVMSpec{Kernel: h.Kernel, RootfsPath: h.Drive, VCPU: h.Cores, MemoryInMb: h.Memory}
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		for i := 0; i < count; i++ {
			if err := firecracker.PrepareSnapshot(ctx, "/usr/bin/firecracker", pool, spec, size); err != nil {
				return err
			}
			cmd.Printf("Prepared %d of %d slots\n", i+1, count)
		}
		return nil
	}}
	prep.Flags().StringVar(&hac, "hac", "hac.toml", "Hardware configuration")
	prep.Flags().StringVar(&pool, "pool", "", "Pool name")
	prep.Flags().IntVar(&count, "count", 1, "Number of independent donors to prepare")
	prep.Flags().Int64Var(&size, "drive-bytes", 512<<20, "Exact size in bytes of each private devmapper workload volume")
	cmd.AddCommand(prep)
	return cmd
}
