//go:build linux

// This one-shot helper runs in the snapshot guest OS before the tenant task.
package main

import (
	"encoding/binary"
	"errors"
	"log"
	"net"
	"os"

	"github.com/mdlayher/vsock"
	"golang.org/x/sys/unix"

	"vistara-node/internal/restoreinit"
)

func checkWorkDisk() error {
	// O_EXCL on a block device rejects a mounted/in-use workload volume.
	f, err := os.OpenFile("/dev/vdb", os.O_RDONLY|unix.O_EXCL|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeDevice == 0 || st.Mode()&os.ModeCharDevice != 0 {
		return errors.New("expected a workload block device")
	}
	if err := unix.IoctlSetInt(int(f.Fd()), unix.BLKFLSBUF, 0); err != nil {
		return err
	}
	var magic [2]byte
	if _, err := f.ReadAt(magic[:], 1024+56); err != nil {
		return err
	}
	if binary.LittleEndian.Uint16(magic[:]) != 0xef53 {
		return errors.New("expected ext4 workload")
	}
	return nil
}

func run() error {
	// Acquire entropy before advertising readiness. No RNG wait lies between
	// the restored host connection and the first challenge byte.
	challenge, err := restoreinit.NewChallenge()
	if err != nil {
		return err
	}
	listener, err := vsock.Listen(restoreinit.Port, nil)
	if err != nil {
		return err
	}
	defer listener.Close()
	probed := false
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		peer, ok := conn.RemoteAddr().(*vsock.Addr)
		if !ok || peer.ContextID != unix.VMADDR_CID_HOST {
			conn.Close()
			continue
		}
		if !probed {
			err := restoreinit.ServeProbe(conn)
			conn.Close()
			if err != nil {
				return err
			}
			probed = true
			continue
		}
		// No reconnect, task-visible command API, or second application.
		defer conn.Close()
		return bootstrap(conn, challenge)
	}
}

func bootstrap(conn net.Conn, challenge [32]byte) error {
	return restoreinit.Guest(conn, challenge, func(ns int64) error {
		ts := unix.NsecToTimespec(ns)
		return unix.ClockSettime(unix.CLOCK_REALTIME, &ts)
	}, checkWorkDisk)
}

func main() {
	if err := run(); err != nil {
		log.Fatal("guest restore bootstrap failed")
	}
}
