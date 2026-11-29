// Package restoreinit performs the pre-workload handshake on a private vsock.
package restoreinit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const Port = 10790

const (
	ClockFailed byte = 1
	DiskFailed  byte = 2
)

// NewChallenge runs in the independently cold-booted donor before it is
// declared ready. That donor is never resumed, and its slot is single-use.
func NewChallenge() ([32]byte, error) {
	var nonce [32]byte
	_, err := rand.Read(nonce[:])
	return nonce, err
}

func setBudget(ctx context.Context, conn net.Conn) error {
	end := time.Now().Add(5 * time.Second)
	if limit, ok := ctx.Deadline(); ok && limit.Before(end) {
		end = limit
	}
	return conn.SetDeadline(end)
}

// ProbeDonor verifies guest userspace has progressed past entropy acquisition
// and is serving. Wait for the guest to close its end before pausing the VMM.
func ProbeDonor(ctx context.Context, conn net.Conn) error {
	if err := setBudget(ctx, conn); err != nil {
		return err
	}
	var nonce [32]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	if _, err := conn.Write(nonce[:]); err != nil {
		return err
	}
	var response [33]byte
	if _, err := io.ReadFull(conn, response[:]); err != nil {
		return err
	}
	if response[0] != 'P' || !bytes.Equal(response[1:], nonce[:]) {
		return errors.New("invalid donor readiness response")
	}
	if n, err := conn.Read(response[:1]); n != 0 || err != io.EOF {
		return errors.New("donor readiness stream did not close")
	}
	return nil
}

func ServeProbe(conn net.Conn) error {
	if err := setBudget(context.Background(), conn); err != nil {
		return err
	}
	var response [33]byte
	response[0] = 'P'
	if _, err := io.ReadFull(conn, response[1:]); err != nil {
		return err
	}
	_, err := conn.Write(response[:])
	return err
}

func Host(ctx context.Context, conn net.Conn) error {
	if err := setBudget(ctx, conn); err != nil {
		return err
	}
	var frame [40]byte
	if _, err := io.ReadFull(conn, frame[:32]); err != nil {
		return fmt.Errorf("read restore challenge: %w", err)
	}
	binary.BigEndian.PutUint64(frame[32:], uint64(time.Now().UnixNano()))
	if _, err := conn.Write(frame[:]); err != nil {
		return err
	}
	var status [1]byte
	if _, err := io.ReadFull(conn, status[:]); err != nil {
		return err
	}
	switch status[0] {
	case 0:
		return nil
	case ClockFailed:
		return errors.New("guest clock synchronization failed")
	case DiskFailed:
		return errors.New("guest workload disk invalidation or ext4 check failed")
	default:
		return errors.New("guest restore bootstrap rejected request")
	}
}

func Guest(conn net.Conn, nonce [32]byte, setClock func(int64) error, checkDisk func() error) error {
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if _, err := conn.Write(nonce[:]); err != nil {
		return err
	}
	var frame [40]byte
	if _, err := io.ReadFull(conn, frame[:]); err != nil {
		return err
	}
	ns := int64(binary.BigEndian.Uint64(frame[32:]))
	if !bytes.Equal(nonce[:], frame[:32]) || ns < 946684800e9 || ns >= 4102444800e9 {
		return errors.New("invalid fresh host time response")
	}
	var status byte
	if err := setClock(ns); err != nil {
		status = ClockFailed
	} else if err := checkDisk(); err != nil {
		status = DiskFailed
	}
	_, err := conn.Write([]byte{status})
	if status != 0 {
		return errors.New("guest restore preparation failed")
	}
	return err
}
