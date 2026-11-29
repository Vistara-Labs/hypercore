package cluster

import (
	"bytes"
	"errors"
	"io"
	"sync"

	"github.com/containerd/containerd/cio"
)

// Both output streams share one bounded log. Opening through openLog for each
// chunk keeps descriptors independent of which client handles task deletion.
type guestLogWriter struct {
	mu      sync.Mutex
	dir, id string
	full    bool
}

func (w *guestLogWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	count := len(data)
	if w.full || count == 0 {
		return count, nil
	}
	f, err := openLog(w.dir, w.id, true)
	if err != nil {
		return 0, err
	}
	offset, err := f.Seek(0, io.SeekEnd)
	if err == nil {
		remain := int64(maxLogBytes) - offset
		if remain < 0 {
			remain = 0
		}
		if int64(count) >= remain {
			data = data[:remain]
			w.full = true
		}
		if len(data) > 0 {
			_, err = f.Write(data)
		}
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return 0, err
	}
	return count, nil
}
func guestIO(dir, fifos string) cio.Creator {
	return func(id string) (cio.IO, error) {
		if _, err := prepareLogPath(dir, id); err != nil {
			return nil, err
		}
		sink := &guestLogWriter{dir: dir, id: id}
		return cio.NewCreator(cio.WithFIFODir(fifos), cio.WithStreams(bytes.NewReader(nil), sink, sink))(id)
	}
}
