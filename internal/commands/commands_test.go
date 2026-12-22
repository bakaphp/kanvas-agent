package commands

import (
	"io/fs"
	"strings"
	"testing"
)

func TestCappedBufferTruncates(t *testing.T) {
	b := &cappedBuffer{limit: 5}
	_, _ = b.Write([]byte("abc"))
	_, _ = b.Write([]byte("defg"))
	_, _ = b.Write([]byte("h"))
	if b.buf.String() != "abcde" || !b.truncated {
		t.Errorf("buf = %q truncated %v", b.buf.String(), b.truncated)
	}
}

func TestFileMode(t *testing.T) {
	for in, want := range map[int]fs.FileMode{420: 0o644, 0o755: 0o755, 644: 0o644, 755: 0o755, 600: 0o600} {
		if got := fileMode(in); got != want {
			t.Errorf("fileMode(%d) = %o, want %o", in, got, want)
		}
	}
}

func TestResolvePath(t *testing.T) {
	t.Setenv("HOME", "/home/runner")
	for in, want := range map[string]string{
		"~":            "/home/runner",
		"~/a/b":        "/home/runner/a/b",
		"repo/x.txt":   "/home/runner/repo/x.txt",
		"/etc/hosts":   "/etc/hosts",
		"/tmp/../etc/": "/etc",
	} {
		if got := ResolvePath(in); got != want {
			t.Errorf("ResolvePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEnvPrependsHomebrew(t *testing.T) {
	t.Setenv("PATH", "/usr/bin:/bin")
	path := PathFromEnv(Env())
	if !strings.HasSuffix(path, "/usr/bin:/bin") {
		t.Errorf("PATH = %q", path)
	}
}
