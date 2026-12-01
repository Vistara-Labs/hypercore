package hypercore

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

func Run() {
	cfg := &Config{}
	cmd := &cobra.Command{
		Use:   "vs",
		Short: "Hypercore - Vistara node",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			BindCommandToViper(cmd)

			return nil
		},
		RunE: func(c *cobra.Command, _ []string) error {
			return c.Help()
		},
	}

	cmd.AddCommand(APICommand())
	cmd.AddCommand(ClusterCommand(cfg))
	cmd.AddCommand(AttachCommand(cfg))
	cmd.AddCommand(ExecCommand(cfg))
	cmd.AddCommand(ListCommand(cfg))
	cmd.AddCommand(SpawnCommand(cfg))
	cmd.AddCommand(SnapshotCommand())
	cmd.AddCommand(WarmCommand())
	cmd.AddCommand(ImageCommand())
	cmd.AddCommand(StopCommand(cfg))
	cmd.AddCommand(TestCommand())

	if err := cmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}
