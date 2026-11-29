package hypercore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"vistara-node/pkg/containerd"
)

// ExecCommand runs one guest process with its own FIFOs. Unlike attach, it
// never shares the primary task's stdout with another reader, such as the
// cluster log sink, so its output cannot be consumed by a competing reader.
func ExecCommand(cfg *Config) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "exec ID -- COMMAND [ARG...]",
		Short: "run a command in a guest and return its exit status",
		Args:  cobra.MinimumNArgs(2),
		PreRunE: func(c *cobra.Command, _ []string) error {
			BindCommandToViper(c)
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 1 {
				return errors.New("separate the guest command with --")
			}
			repo, err := containerd.NewMicroVMRepository(containerdConfig(cfg))
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(repo.GetContext(cmd.Context()), timeout)
			defer cancel()
			container, err := repo.GetContainer(ctx, args[0])
			if err != nil {
				return err
			}
			code, err := containerd.ExecGuest(ctx, container, args[1:], os.Stdin, os.Stdout, os.Stderr)
			if err != nil {
				return err
			}
			if code != 0 {
				cmd.SilenceUsage = true
				return fmt.Errorf("guest command exited %d", code)
			}
			return nil
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Second, "Maximum time for the guest command")
	AddCommonFlags(cmd, cfg)
	return cmd
}
