package commands

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

const (
	DefaultShellTimeout = 30
	MaxShellTimeout     = 3600
	MaxShellOutput      = 16 << 20
)

type ShellPayload struct {
	Script         string `json:"script"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	Stream         bool   `json:"stream"`
}

type ShellResult struct {
	ExitCode     int    `json:"exit_code"`
	OutputBase64 string `json:"output_base64"`
	Truncated    bool   `json:"truncated"`
	TimedOut     bool   `json:"timed_out"`
	DurationMS   int64  `json:"duration_ms"`
}

// cappedBuffer is handed to the process as both stdout and stderr so the two
// streams interleave in the order they were written.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	room := b.limit - b.buf.Len()
	if room <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > room {
		b.buf.Write(p[:room])
		b.truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

// Shell runs a script. With "stream": true in the payload and a sink, output
// is posted through sink as it arrives and the result only carries what could
// not be sent.
func Shell(ctx context.Context, raw json.RawMessage, commandTimeout int, sink ChunkSink) (any, error) {
	var p ShellPayload
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("invalid shell.exec payload: %w", err)
		}
	}
	timeout := p.TimeoutSeconds
	if timeout <= 0 {
		timeout = commandTimeout
	}
	if timeout <= 0 {
		timeout = DefaultShellTimeout
	}
	timeout = min(timeout, MaxShellTimeout)

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(runCtx, "cmd", "/C", p.Script)
	} else {
		cmd = exec.CommandContext(runCtx, "/bin/sh", "-c", p.Script)
	}
	cmd.Dir = homeDir()
	cmd.Env = Env()
	out := &cappedBuffer{limit: MaxShellOutput}
	var stream *streamer
	if p.Stream && sink != nil {
		stream = newStreamer(sink, cancel)
		cmd.Stdout = stream
		cmd.Stderr = stream
	} else {
		cmd.Stdout = out
		cmd.Stderr = out
	}
	setProcessGroup(cmd)
	// A grandchild that inherited the pipes and escaped the group kill must
	// not keep Wait blocked forever.
	cmd.WaitDelay = 5 * time.Second

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("could not start shell: %w", err)
	}
	if stream != nil {
		// Chunks post on the agent's ctx, not runCtx: output written before a
		// timeout must still reach Kanvas.
		go stream.run(ctx)
	}
	waitErr := cmd.Wait()
	res := ShellResult{
		ExitCode:   -1,
		DurationMS: time.Since(start).Milliseconds(),
		TimedOut:   errors.Is(runCtx.Err(), context.DeadlineExceeded),
	}
	if stream != nil {
		unsent, truncated := stream.finish()
		res.OutputBase64 = base64.StdEncoding.EncodeToString(unsent)
		res.Truncated = truncated
	}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	var exitErr *exec.ExitError
	if waitErr != nil && !errors.As(waitErr, &exitErr) && !errors.Is(waitErr, exec.ErrWaitDelay) && !res.TimedOut && ctx.Err() == nil {
		return nil, fmt.Errorf("shell failed: %w", waitErr)
	}
	if stream == nil {
		out.mu.Lock()
		res.OutputBase64 = base64.StdEncoding.EncodeToString(out.buf.Bytes())
		res.Truncated = out.truncated
		out.mu.Unlock()
	}
	return res, nil
}
