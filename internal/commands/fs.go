package commands

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

const MaxReadBytes = 64 << 20

type fsReadPayload struct {
	Path string `json:"path"`
}

type fsWritePayload struct {
	Path          string `json:"path"`
	ContentBase64 string `json:"content_base64"`
	Mode          *int   `json:"mode"`
}

func FSRead(raw json.RawMessage) (any, error) {
	var p fsReadPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("invalid fs.read payload: %w", err)
	}
	if p.Path == "" {
		return nil, errors.New("path is required")
	}
	f, err := os.Open(ResolvePath(p.Path))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("not found: %s", p.Path)
		}
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.IsDir() {
		return nil, fmt.Errorf("is a directory: %s", p.Path)
	}
	content, err := io.ReadAll(io.LimitReader(f, MaxReadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(content) > MaxReadBytes {
		return nil, fmt.Errorf("file larger than %d bytes: %s", MaxReadBytes, p.Path)
	}
	return map[string]string{"content_base64": base64.StdEncoding.EncodeToString(content)}, nil
}

func FSWrite(raw json.RawMessage) (any, error) {
	var p fsWritePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("invalid fs.write payload: %w", err)
	}
	if p.Path == "" {
		return nil, errors.New("path is required")
	}
	content, err := base64.StdEncoding.DecodeString(p.ContentBase64)
	if err != nil {
		return nil, fmt.Errorf("content_base64 is not valid base64: %w", err)
	}
	mode := fs.FileMode(0o644)
	if p.Mode != nil {
		mode = fileMode(*p.Mode)
	}
	path := ResolvePath(p.Path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, content, mode); err != nil {
		return nil, err
	}
	// WriteFile only applies the mode on create; an explicit mode must also
	// win over an existing file's (e.g. making a script executable).
	if p.Mode != nil {
		if err := os.Chmod(path, mode); err != nil {
			return nil, err
		}
	}
	return map[string]int{"bytes": len(content)}, nil
}

// fileMode accepts both the real value (420 for 0644) and the octal digits
// written as a decimal number (644), which JSON senders often do since JSON
// has no octal literals.
func fileMode(m int) fs.FileMode {
	if m > 0o777 {
		if v, err := strconv.ParseUint(strconv.Itoa(m), 8, 32); err == nil && v <= 0o7777 {
			return fs.FileMode(v) & fs.ModePerm
		}
	}
	return fs.FileMode(m) & fs.ModePerm
}
