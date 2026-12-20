package commands

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestStreamerSplitsChunksAndKeepsOrder(t *testing.T) {
	var mu sync.Mutex
	var sent [][]byte
	s := newStreamer(func(_ context.Context, c []byte) error {
		mu.Lock()
		sent = append(sent, c)
		mu.Unlock()
		return nil
	}, func() {})
	go s.run(context.Background())
	want := bytes.Repeat([]byte("0123456789"), 20000)
	for i := 0; i < len(want); i += 1000 {
		_, _ = s.Write(want[i:min(i+1000, len(want))])
	}
	unsent, truncated := s.finish()
	if unsent != nil || truncated {
		t.Errorf("unsent %d truncated %v", len(unsent), truncated)
	}
	var got []byte
	for _, c := range sent {
		if len(c) == 0 || len(c) > streamChunkSize {
			t.Errorf("chunk of %d bytes", len(c))
		}
		got = append(got, c...)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("sent %d bytes, want %d in order", len(got), len(want))
	}
}

func TestStreamerAbandonsAfterRetriesAndKeepsRemainder(t *testing.T) {
	defer func(d time.Duration) { streamRetryDelay = d }(streamRetryDelay)
	streamRetryDelay = time.Millisecond
	attempts := 0
	killed := false
	s := newStreamer(func(context.Context, []byte) error {
		attempts++
		return errors.New("HTTP 502")
	}, func() { killed = true })
	go s.run(context.Background())
	_, _ = s.Write([]byte("first "))
	time.Sleep(2 * streamFlushInterval)
	_, _ = s.Write([]byte("second"))
	unsent, truncated := s.finish()
	if string(unsent) != "first second" || truncated || killed {
		t.Errorf("unsent %q truncated %v killed %v", unsent, truncated, killed)
	}
	if attempts != 1+streamRetries {
		t.Errorf("attempts = %d", attempts)
	}
}

func TestStreamerCapsRemainder(t *testing.T) {
	s := newStreamer(nil, func() {})
	s.state = abandoned
	_, _ = s.Write(make([]byte, MaxShellOutput-1))
	_, _ = s.Write([]byte("ab"))
	close(s.finished)
	unsent, truncated := s.finish()
	if len(unsent) != MaxShellOutput || !truncated {
		t.Errorf("unsent %d truncated %v", len(unsent), truncated)
	}
}

func TestStreamerGoneKills(t *testing.T) {
	killed := make(chan struct{})
	s := newStreamer(func(context.Context, []byte) error { return ErrStreamGone }, func() { close(killed) })
	go s.run(context.Background())
	_, _ = s.Write([]byte("x"))
	select {
	case <-killed:
	case <-time.After(time.Second):
		t.Fatal("not killed after a 404")
	}
	_, _ = s.Write([]byte("dropped"))
	if unsent, _ := s.finish(); unsent != nil {
		t.Errorf("unsent = %q", unsent)
	}
}
