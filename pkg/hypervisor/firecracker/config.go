package firecracker

import (
	"fmt"
	"runtime"
	"vistara-node/pkg/hypervisor/shared"
	"vistara-node/pkg/models"
	"vistara-node/pkg/network"
)

type ConfigOption func(cfg *VmmConfig) error

func CreateConfig(opts ...ConfigOption) (*VmmConfig, error) {
	cfg := &VmmConfig{}

	for _, opt := range opts {
		if err := opt(cfg); err != nil {
			return nil, fmt.Errorf("creating firecracker configuration: %w", err)
		}
	}

	return cfg, nil
}

func WithMicroVM(vm *models.MicroVM, vsockPath string) ConfigOption {
	return func(cfg *VmmConfig) error {
		mac, addr, err := network.GetLinkMacIPNet("eth0")
		if err != nil {
			return fmt.Errorf("failed to get link IP: %w", err)
		}
		// Use the gateway and prefix the network setup installed. Deriving them
		// from the guest address (x.y.z.1, classful /8) breaks past the first /24.
		gw, err := network.DefaultGateway()
		if err != nil {
			return fmt.Errorf("failed to get default gateway: %w", err)
		}

		cfg.MachineConfig = MachineConfig{
			MemSizeMib: int64(vm.Spec.MemoryInMb),
			VcpuCount:  int64(vm.Spec.VCPU),
			SMT:        runtime.GOARCH == "amd64",
		}

		cfg.NetDevices = []NetworkInterfaceConfig{
			{
				IfaceID:     "eth0",
				HostDevName: "tap0",
				GuestMAC:    mac.String(),
			},
		}

		cfg.BlockDevices = []BlockDeviceConfig{
			{
				ID:           "rootfs",
				IsReadOnly:   true,
				IsRootDevice: true,
				PathOnHost:   vm.Spec.RootfsPath,
				CacheType:    CacheTypeUnsafe,
			},
			{
				ID:           "image",
				IsReadOnly:   false,
				IsRootDevice: false,
				PathOnHost:   vm.Spec.ImagePath,
				CacheType:    CacheTypeUnsafe,
			},
		}

		cfg.VsockDevice = &VsockDeviceConfig{
			GuestCID: 0,
			UDSPath:  vsockPath,
		}

		kernelCmdLine := DefaultKernelCmdLine()
		kernelCmdLine.Set("ip", network.GuestIPArg(addr, gw))
		kernelArgs := kernelCmdLine.String()

		bootSourceConfig := BootSourceConfig{
			KernelImagePage: vm.Spec.Kernel,
			BootArgs:        &kernelArgs,
		}
		cfg.BootSource = bootSourceConfig

		return nil
	}
}

func DefaultKernelCmdLine() shared.KernelCmdLine {
	return shared.KernelCmdLine{
		"console":                             "ttyS0",
		"reboot":                              "k",
		"panic":                               "1",
		"pci":                                 "off",
		"i8042.noaux":                         "",
		"i8042.nomux":                         "",
		"i8042.nopnp":                         "",
		"i8042.dumbkbd":                       "",
		"systemd.journald.forward_to_console": "",
		"systemd.unit":                        "firecracker.target",
		"init":                                "/sbin/overlay-init",
	}
}

func WithState(vmState *State) ConfigOption {
	return func(cfg *VmmConfig) error {
		cfg.Logger = &LoggerConfig{
			LogPath:       vmState.LogPath(),
			Level:         LogLevelDebug,
			ShowLevel:     true,
			ShowLogOrigin: true,
		}
		cfg.Metrics = &MetricsConfig{
			Path: vmState.MetricsPath(),
		}

		return nil
	}
}
