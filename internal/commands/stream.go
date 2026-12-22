package commands

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"
)

// ChunkSink posts one chunk of a streamed shell.exec's output to Kanvas.
type ChunkSink func(ctx context.Context, chunk []byte) error

// ErrStreamGone is what a ChunkSink returns when Kanvas has stopped listening
// to a command's output: the command is killed at once.
var ErrStreamGone = errors.New("kanvas stopped listening to this command's output")

const (
	streamChunkSize     = 64 << 10
	streamFlushInterval = 250 * time.Millisecond
	streamRetries       = 3
	// Past this much unsent output, writes block, so a script that prints
	// faster than Kanvas accepts it is slowed down instead of filling memory.
	streamMaxPending = 1 << 20
)

var streamRetryDelay = 500 * time.Millisecond

type streamState int

const (
	streaming streamState = iota
	abandoned
	gone
)

// streamer is handed to the process as stdout and stderr; one goroutine
// (run) posts what it buffers, in order.
type streamer struct {
	sink ChunkSink
	kill func()

	mu        sync.Mutex
	cond      *sync.Cond
	pending   []byte
	state     streamState
	truncated bool

	full     chan struct{}
	done     chan struct{}
	finished chan struct{}
}

func newStreamer(sink ChunkSink, kill func()) *streamer {
	s := &streamer{
		sink:     sink,
		kill:     kill,
		full:     make(chan struct{}, 1),
		done:     make(chan struct{}),
		finished: make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *streamer) Write(p []byte) (int, error) {
	n := len(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.state == streaming && len(s.pending) >= streamMaxPending {
		s.cond.Wait()
	}
	switch s.state {
	case gone:
	case abandoned:
		room := MaxShellOutput - len(s.pending)
		if len(p) > room {
			s.truncated = true
			p = p[:max(room, 0)]
		}
		s.pending = append(s.pending, p...)
	default:
		s.pending = append(s.pending, p...)
		if len(s.pending) >= streamChunkSize {
			select {
			case s.full <- struct{}{}:
			default:
			}
		}
	}
	return n, nil
}

// run flushes every interval, when a chunk's worth is buffered, and a last
// time once the process has ended (done is closed).
func (s *streamer) run(ctx context.Context) {
	defer close(s.finished)
	t := time.NewTicker(streamFlushInterval)
	defer t.Stop()
	for {
		final := false
		select {
		case <-t.C:
		case <-s.full:
		case <-s.done:
			final = true
		}
		if !s.flush(ctx) || final {
			return
		}
	}
}

// flush sends everything buffered; false once streaming has stopped for good.
func (s *streamer) flush(ctx context.Context) bool {
	for {
		s.mu.Lock()
		n := min(len(s.pending), streamChunkSize)
		if n == 0 {
			s.mu.Unlock()
			return true
		}
		chunk := bytes.Clone(s.pending[:n])
		s.mu.Unlock()

		err := s.send(ctx, chunk)

		s.mu.Lock()
		switch {
		case err == nil:
			s.pending = s.pending[n:]
			if len(s.pending) == 0 {
				s.pending = nil
			}
		case errors.Is(err, ErrStreamGone):
			s.state = gone
			s.pending = nil
		default:
			// The chunk that failed is still at the front of pending, so the
			// final result carries everything Kanvas has not seen.
			s.state = abandoned
			if len(s.pending) > MaxShellOutput {
				s.pending = s.pending[:MaxShellOutput]
				s.truncated = true
			}
		}
		state := s.state
		s.cond.Broadcast()
		s.mu.Unlock()

		switch state {
		case gone:
			s.kill()
			return false
		case abandoned:
			return false
		}
	}
}

func (s *streamer) send(ctx context.Context, chunk []byte) error {
	var err error
	for attempt := 0; attempt <= streamRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(streamRetryDelay):
			}
		}
		err = s.sink(ctx, chunk)
		if err == nil || errors.Is(err, ErrStreamGone) {
			return err
		}
	}
	return err
}

// finish waits for the last flush and returns what was never sent.
func (s *streamer) finish() (unsent []byte, truncated bool) {
	close(s.done)
	<-s.finished
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != abandoned {
		return nil, false
	}
	return s.pending, s.truncated
}
