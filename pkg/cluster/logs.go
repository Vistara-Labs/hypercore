package cluster

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const (
	workloadLogDir = "/tmp/hypercore"
	maxLogBytes    = 512 << 10
	// encoding/json can expand one log byte into a six-byte escape.
	maxLogEnvelope = 6*maxLogBytes + 128
)

var (
	errLogID          = errors.New("invalid workload identifier")
	errLogUnavailable = errors.New("workload log unavailable")
	errLogTooLarge    = errors.New("workload log exceeds size limit")
)

func validLogID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func openLog(dir, id string, create bool) (*os.File, error) {
	if !validLogID(id) {
		return nil, errLogID
	}
	if create {
		if err := os.Mkdir(dir, 0750); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, errLogUnavailable
		}
	}
	dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errLogUnavailable
	}
	defer unix.Close(dfd)
	var st unix.Stat_t
	if err := unix.Fstat(dfd, &st); err != nil || int(st.Uid) != os.Geteuid() || st.Mode&0022 != 0 {
		return nil, errLogUnavailable
	}
	flags := unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_RDONLY
	if create {
		flags = unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_WRONLY | unix.O_CREAT
	}
	fd, err := unix.Openat(dfd, id, flags, 0600)
	if err != nil {
		return nil, errLogUnavailable
	}
	if err := unix.Fstat(fd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() || st.Mode&0022 != 0 || st.Nlink != 1 {
		unix.Close(fd)
		return nil, errLogUnavailable
	}
	return os.NewFile(uintptr(fd), id), nil
}

func prepareLogPath(dir, id string) (string, error) {
	f, err := openLog(dir, id, true)
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", errLogUnavailable
	}
	return filepath.Join(dir, id), nil
}

func boundedLog(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, errLogUnavailable
	}
	if int64(len(data)) > limit {
		return nil, errLogTooLarge
	}
	return data, nil
}

func readWorkloadLog(dir, id string) ([]byte, error) {
	f, err := openLog(dir, id, false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return boundedLog(f, maxLogBytes)
}
