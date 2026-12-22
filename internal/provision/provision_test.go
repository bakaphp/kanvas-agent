package provision

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type tarEntry struct {
	name, body, link string
	typ              byte
	mode             int64
}

func tarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link, Size: int64(len(e.body))}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if e.typ != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			_, _ = tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	zw.Close()
	return buf.Bytes()
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// files serves fixed paths over TLS and counts requests per path.
type files struct {
	mu    sync.Mutex
	body  map[string][]byte
	count map[string]int
}

func serve(t *testing.T, body map[string][]byte) (*httptest.Server, *files, *Installer) {
	f := &files{body: body, count: map[string]int{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.count[r.URL.Path]++
		b, ok := f.body[r.URL.Path]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv, f, &Installer{HTTP: srv.Client()}
}

func TestZipMemberInstalledWithMode(t *testing.T) {
	archive := zipOf(t, map[string]string{"opencode": "#!/bin/sh\necho hi\n", "README.md": "x"})
	srv, _, in := serve(t, map[string][]byte{"/opencode-darwin-arm64.zip": archive})
	root := t.TempDir()
	var lines []string
	got, err := in.Ensure(context.Background(), root, []Artifact{{
		Name: "opencode", Version: "2.2.5", URL: srv.URL + "/opencode-darwin-arm64.zip", SHA256: sum(archive),
		Format: "zip", Member: "opencode", Target: "bin/opencode-2.2.5", Mode: "0755",
	}}, func(s string) { lines = append(lines, s) })
	if err != nil {
		t.Fatal(err)
	}
	if got["opencode"] != "2.2.5" {
		t.Errorf("installed = %v", got)
	}
	fi, err := os.Stat(filepath.Join(root, "bin", "opencode-2.2.5"))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v", fi.Mode())
	}
	marker, _ := os.ReadFile(filepath.Join(root, ".provision", "opencode-2.2.5.sha256"))
	if strings.TrimSpace(string(marker)) != sum(archive) {
		t.Errorf("marker = %q", marker)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "Downloading opencode 2.2.5") {
		t.Errorf("progress = %v", lines)
	}
	if left, _ := os.ReadDir(filepath.Join(root, "tmp")); len(left) != 0 {
		t.Errorf("tmp not cleaned: %v", left)
	}
	if Installed(root)["opencode"] != "2.2.5" {
		t.Errorf("Installed() = %v", Installed(root))
	}
}

func TestTarGzStripKeepsModesAndInternalSymlink(t *testing.T) {
	archive := tarGz(t, []tarEntry{
		{name: "node-v26/", typ: tar.TypeDir, mode: 0o755},
		{name: "node-v26/bin/", typ: tar.TypeDir, mode: 0o755},
		{name: "node-v26/bin/node", typ: tar.TypeReg, body: "ELF", mode: 0o755},
		{name: "node-v26/lib/node_modules/npm/bin/npm-cli.js", typ: tar.TypeReg, body: "js", mode: 0o644},
		{name: "node-v26/bin/npm", typ: tar.TypeSymlink, link: "../lib/node_modules/npm/bin/npm-cli.js"},
	})
	sums := "deadbeef  other.tar.gz\n" + sum(archive) + " *node-v26-darwin-arm64.tar.gz\n"
	srv, f, in := serve(t, map[string][]byte{
		"/dist/node-v26-darwin-arm64.tar.gz": archive,
		"/dist/SHASUMS256.txt":               []byte(sums),
	})
	root := t.TempDir()
	// An older install at the target is replaced.
	if err := os.MkdirAll(filepath.Join(root, "runtime", "node-v26", "stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := Artifact{
		Name: "node", Version: "26.15.1", URL: srv.URL + "/dist/node-v26-darwin-arm64.tar.gz",
		ChecksumsURL: srv.URL + "/dist/SHASUMS256.txt", Format: "tar.gz", StripComponents: 1, Target: "runtime/node-v26",
	}
	if _, err := in.Ensure(context.Background(), root, []Artifact{a}, nil); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(root, "runtime", "node-v26")
	if fi, err := os.Stat(filepath.Join(base, "bin", "node")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("bin/node: %v %v", fi, err)
	}
	if link, err := os.Readlink(filepath.Join(base, "bin", "npm")); err != nil || link != "../lib/node_modules/npm/bin/npm-cli.js" {
		t.Errorf("bin/npm link = %q, %v", link, err)
	}
	if b, err := os.ReadFile(filepath.Join(base, "bin", "npm")); err != nil || string(b) != "js" {
		t.Errorf("bin/npm resolves to %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(base, "stale")); !os.IsNotExist(err) {
		t.Error("old target not replaced")
	}

	// Second run: marker matches, only the checksums file is fetched.
	var lines []string
	got, err := in.Ensure(context.Background(), root, []Artifact{a}, func(s string) { lines = append(lines, s) })
	if err != nil || got["node"] != "26.15.1" {
		t.Fatalf("second ensure: %v %v", got, err)
	}
	if n := f.count["/dist/node-v26-darwin-arm64.tar.gz"]; n != 1 {
		t.Errorf("archive downloaded %d times, want 1", n)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "already installed") {
		t.Errorf("progress = %v", lines)
	}
}

func TestChecksumMismatchLeavesNothing(t *testing.T) {
	archive := zipOf(t, map[string]string{"opencode": "x"})
	srv, _, in := serve(t, map[string][]byte{"/o.zip": archive})
	root := t.TempDir()
	got, err := in.Ensure(context.Background(), root, []Artifact{{
		Name: "opencode", Version: "1", URL: srv.URL + "/o.zip", SHA256: strings.Repeat("ab", 32),
		Format: "zip", Member: "opencode", Target: "bin/opencode",
	}}, nil)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
	if len(got) != 0 {
		t.Errorf("installed = %v", got)
	}
	if _, err := os.Stat(filepath.Join(root, "bin", "opencode")); !os.IsNotExist(err) {
		t.Error("target written despite mismatch")
	}
	if left, _ := os.ReadDir(filepath.Join(root, "tmp")); len(left) != 0 {
		t.Errorf("tmp not cleaned: %v", left)
	}
}

func TestChecksumsFileWithoutTheArchive(t *testing.T) {
	srv, _, in := serve(t, map[string][]byte{"/a.zip": zipOf(t, nil), "/SUMS": []byte(strings.Repeat("ab", 32) + "  b.zip\n")})
	_, err := in.Ensure(context.Background(), t.TempDir(), []Artifact{{
		Name: "x", Version: "1", URL: srv.URL + "/a.zip", ChecksumsURL: srv.URL + "/SUMS", Format: "zip", Target: "x",
	}}, nil)
	if err == nil || !strings.Contains(err.Error(), "a.zip is not listed") {
		t.Fatalf("err = %v", err)
	}
}

func TestRejectsTraversal(t *testing.T) {
	archive := tarGz(t, []tarEntry{
		{name: "pkg/ok", typ: tar.TypeReg, body: "ok"},
		{name: "pkg/../../evil", typ: tar.TypeReg, body: "evil"},
	})
	srv, _, in := serve(t, map[string][]byte{"/p.tar.gz": archive})
	root := t.TempDir()
	_, err := in.Ensure(context.Background(), root, []Artifact{{
		Name: "p", Version: "1", URL: srv.URL + "/p.tar.gz", SHA256: sum(archive), Format: "tar.gz", StripComponents: 1, Target: "runtime/p",
	}}, nil)
	if err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "runtime", "p")); !os.IsNotExist(err) {
		t.Error("target created")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "evil")); !os.IsNotExist(err) {
		t.Error("file written outside the root")
	}
	if left, _ := os.ReadDir(filepath.Join(root, "tmp")); len(left) != 0 {
		t.Errorf("tmp not cleaned: %v", left)
	}
}

func TestRejectsEscapingSymlinks(t *testing.T) {
	for name, entries := range map[string][]tarEntry{
		"relative": {{name: "p/bin/x", typ: tar.TypeSymlink, link: "../../../etc/passwd"}},
		"absolute": {{name: "p/x", typ: tar.TypeSymlink, link: "/etc/passwd"}},
		"chain": {
			{name: "p/a", typ: tar.TypeSymlink, link: "."},
			{name: "p/b", typ: tar.TypeSymlink, link: "a/.."},
		},
		"write through link": {
			{name: "p/d", typ: tar.TypeSymlink, link: "."},
			{name: "p/d/f", typ: tar.TypeReg, body: "x"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			archive := tarGz(t, entries)
			srv, _, in := serve(t, map[string][]byte{"/p.tar.gz": archive})
			root := t.TempDir()
			_, err := in.Ensure(context.Background(), root, []Artifact{{
				Name: "p", Version: "1", URL: srv.URL + "/p.tar.gz", SHA256: sum(archive), Format: "tar.gz", StripComponents: 1, Target: "runtime/p",
			}}, nil)
			if err == nil {
				t.Fatal("escaping symlink accepted")
			}
			if _, err := os.Lstat(filepath.Join(root, "runtime", "p")); !os.IsNotExist(err) {
				t.Error("target created")
			}
		})
	}
}

func TestRefusesNonHTTPS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("plain http fetched")
	}))
	defer srv.Close()
	root := t.TempDir()
	for _, a := range []Artifact{
		{Name: "n", Version: "1", URL: srv.URL + "/n.zip", SHA256: strings.Repeat("ab", 32), Format: "zip", Target: "n"},
		{Name: "n", Version: "1", URL: "https://example.invalid/n.zip", ChecksumsURL: srv.URL + "/SUMS", Format: "zip", Target: "n"},
	} {
		_, err := (&Installer{HTTP: srv.Client()}).Ensure(context.Background(), root, []Artifact{a}, nil)
		if err == nil || !strings.Contains(err.Error(), "non-https") {
			t.Errorf("err = %v", err)
		}
	}
}

func TestRejectsBadTargets(t *testing.T) {
	for _, target := range []string{"", "/etc/x", "../x", "a/../../x", "tmp/x", ".provision/x", "."} {
		if err := validate(Artifact{Name: "n", Version: "1", Target: target}); err == nil {
			t.Errorf("target %q accepted", target)
		}
	}
	if err := validate(Artifact{Name: "../n", Version: "1", Target: "x"}); err == nil {
		t.Error("name with a path accepted")
	}
}

// NOCA's release tarball lists its entries as "./computer_controller" with
// no top directory; strip_components 0 must keep them and their exec bit.
func TestTarGzDotSlashEntriesKeepExecBit(t *testing.T) {
	archive := tarGz(t, []tarEntry{
		{name: "./", typ: tar.TypeDir, mode: 0o755},
		{name: "./computer_controller", typ: tar.TypeReg, body: "MACHO", mode: 0o755},
		{name: "./LICENSE", typ: tar.TypeReg, body: "license", mode: 0o644},
	})
	srv, _, in := serve(t, map[string][]byte{"/noca.tar.gz": archive})
	root := t.TempDir()
	a := Artifact{
		Name: "noca", Version: "0.0.1", URL: srv.URL + "/noca.tar.gz", SHA256: sum(archive),
		Format: "tar.gz", Target: "runtime/noca-v0.0.1",
	}
	if _, err := in.Ensure(context.Background(), root, []Artifact{a}, nil); err != nil {
		t.Fatal(err)
	}
	dir, ok := Path(root, "noca")
	if !ok || dir != filepath.Join(root, "runtime", "noca-v0.0.1") {
		t.Fatalf("Path = %q, %v", dir, ok)
	}
	fi, err := os.Stat(filepath.Join(dir, "computer_controller"))
	if err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("computer_controller: %v %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "LICENSE")); err != nil || fi.Mode().Perm()&0o111 != 0 {
		t.Errorf("LICENSE: %v %v", fi, err)
	}
	if _, ok := Path(root, "node"); ok {
		t.Error("Path found an artifact that was never installed")
	}
}
