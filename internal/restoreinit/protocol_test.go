package restoreinit

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestBootstrap(t *testing.T) {
	for _, tc := range []struct{ clockOK, diskOK bool }{{true, true}, {false, true}, {true, false}} {
		host, guest := net.Pipe()
		clockSeen, diskSeen := false, false
		finished := make(chan error, 1)
		go func() {
			defer guest.Close()
			finished <- Guest(guest, [32]byte{}, func(ns int64) error {
				clockSeen = time.Since(time.Unix(0, ns)).Abs() < 5*time.Second
				if !tc.clockOK {
					return errors.New("test")
				}
				return nil
			}, func() error {
				diskSeen = true
				if !tc.diskOK {
					return errors.New("test")
				}
				return nil
			})
		}()
		err := Host(context.Background(), host)
		host.Close()
		guestErr := <-finished
		if !clockSeen || diskSeen != tc.clockOK || (err == nil) != (tc.clockOK && tc.diskOK) || (guestErr == nil) != (err == nil) {
			t.Fatalf("unexpected bootstrap outcome: %+v, %v, %v", tc, err, guestErr)
		}
	}
}

func TestWrongChallengeHasNoSideEffects(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	done := make(chan error, 1)
	go func() {
		defer guest.Close()
		done <- Guest(guest, [32]byte{}, func(int64) error { panic("clock touched") }, func() error { panic("disk touched") })
	}()
	var frame [40]byte
	if _, err := io.ReadFull(host, frame[:32]); err != nil {
		t.Fatal(err)
	}
	frame[0] ^= 1
	binary.BigEndian.PutUint64(frame[32:], uint64(time.Now().UnixNano()))
	if _, err := host.Write(frame[:]); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("accepted wrong challenge")
	}
}

func TestDonorProbeRequiresCompletedGuestExchange(t *testing.T) {
	host, guest := net.Pipe()
	done := make(chan error, 1)
	go func() {
		err := ServeProbe(guest)
		guest.Close()
		done <- err
	}()
	defer host.Close()
	if err := ProbeDonor(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRestoreBudgetAppliesBeforeFirstByte(t *testing.T) {
	host, guest := net.Pipe()
	defer host.Close()
	defer guest.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	before := time.Now()
	if err := Host(ctx, host); err == nil || time.Since(before) > time.Second {
		t.Fatal("restore handshake exceeded parent deadline or incorrectly succeeded")
	}
}
