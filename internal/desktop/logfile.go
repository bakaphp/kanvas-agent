package desktop

import (
	"os"
	"sync"
)

const maxLog = 20 << 20

// cappedLog is the controller's stdout and stderr. It starts empty on every
// start and starts over when it reaches the cap, so a chatty controller
// cannot fill the disk.
type cappedLog struct {
	mu    sync.Mutex
	f     *os.File
	n     int64
	limit int64
}

func openLog(p string, limit int64) (*cappedLog, error) {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &cappedLog{f: f, limit: limit}, nil
}

func (l *cappedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// The full length is always reported: a short write would stop the
	// copier exec runs and leave the controller blocked on a full pipe.
	full := len(p)
	if l.n+int64(len(p)) > l.limit {
		if err := l.f.Truncate(0); err != nil {
			return full, nil
		}
		if _, err := l.f.Seek(0, 0); err != nil {
			return full, nil
		}
		l.n = 0
		note := []byte("[kanvas-agent: log truncated at the size cap]\n")
		if n, err := l.f.Write(note); err == nil {
			l.n += int64(n)
		}
		if int64(len(p)) > l.limit {
			p = p[int64(len(p))-l.limit/2:]
		}
	}
	n, _ := l.f.Write(p)
	l.n += int64(n)
	return full, nil
}

func (l *cappedLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}
