// Package provision downloads and installs the runtime pieces Kanvas lists in
// hello (node, opencode, ...) under the machine's workspace root, with no
// sudo and no package manager. Every archive is checked against a sha256
// before anything is unpacked, and nothing is written outside the root.
package provision

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxDownload  = 1 << 30
	maxChecksums = 1 << 20
	// maxExtracted bounds what an archive may unpack to, against archive bombs.
	maxExtracted = 4 << 30

	markerDir = ".provision"
	tmpDir    = "tmp"
	stateFile = "installed.json"
)

// Artifact is one entry of hello's "provision" list. Target is relative to
// the workspace root. Exactly one of SHA256 / ChecksumsURL is expected;
// SHA256 wins when both are set.
type Artifact struct {
	Name            string `json:"name"`
	Version         string `json:"version"`
	URL             string `json:"url"`
	SHA256          string `json:"sha256"`
	ChecksumsURL    string `json:"checksums_url"`
	Format          string `json:"format"`
	StripComponents int    `json:"strip_components"`
	Member          string `json:"member"`
	Target          string `json:"target"`
	Mode            string `json:"mode"`
}

func (a Artifact) label() string { return a.Name + " " + a.Version }

// Installer downloads with HTTP; tests give it an httptest TLS client.
type Installer struct {
	HTTP *http.Client
}

// Ensure installs every artifact that is not already in place and returns
// name → version of everything installed and verified, including what was
// already there. One artifact failing does not stop the others; the errors
// are joined.
func Ensure(ctx context.Context, root string, artifacts []Artifact, progress func(string)) (map[string]string, error) {
	return (&Installer{}).Ensure(ctx, root, artifacts, progress)
}

func (in *Installer) Ensure(ctx context.Context, root string, artifacts []Artifact, progress func(string)) (map[string]string, error) {
	if progress == nil {
		progress = func(string) {}
	}
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("workspace root %q is not absolute", root)
	}
	for _, dir := range []string{root, filepath.Join(root, markerDir), filepath.Join(root, tmpDir)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	installed := map[string]string{}
	st := readState(root)
	var errs []error
	for _, a := range artifacts {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		sum, err := in.ensureOne(ctx, root, a, progress)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.label(), err))
			continue
		}
		installed[a.Name] = a.Version
		st[a.Name] = stateEntry{Version: a.Version, Target: a.Target, SHA256: sum}
	}
	if err := writeState(root, st); err != nil {
		errs = append(errs, err)
	}
	return installed, errors.Join(errs...)
}

// Installed reads what an earlier Ensure left in place, without the network,
// so the first hello after a restart already reports it.
func Installed(root string) map[string]string {
	out := map[string]string{}
	for name, e := range readState(root) {
		a := Artifact{Name: name, Version: e.Version, Target: e.Target}
		if validate(a) != nil {
			continue
		}
		if markerMatches(root, a, e.SHA256) {
			out[name] = e.Version
		}
	}
	return out
}

// Path is where an installed and verified artifact lives, so a worker can
// find its executable without knowing the target Kanvas chose.
func Path(root, name string) (string, bool) {
	e, ok := readState(root)[name]
	if !ok {
		return "", false
	}
	a := Artifact{Name: name, Version: e.Version, Target: e.Target}
	if validate(a) != nil || !markerMatches(root, a, e.SHA256) {
		return "", false
	}
	return filepath.Join(root, filepath.FromSlash(e.Target)), true
}

func (in *Installer) client() *http.Client {
	c := http.Client{}
	if in.HTTP != nil {
		c = *in.HTTP
	}
	// GitHub release URLs redirect to a CDN; a redirect must stay on HTTPS.
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("redirect to non-https %s refused", req.URL.Redacted())
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}
	return &c
}

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

func validate(a Artifact) error {
	if !safeName.MatchString(a.Name) || !safeName.MatchString(a.Version) {
		return fmt.Errorf("invalid name or version %q %q", a.Name, a.Version)
	}
	t := filepath.ToSlash(a.Target)
	if t == "" || path.IsAbs(t) || path.Clean(t) != t || t == "." || t == ".." || strings.HasPrefix(t, "../") {
		return fmt.Errorf("invalid target %q", a.Target)
	}
	if top := strings.SplitN(t, "/", 2)[0]; top == markerDir || top == tmpDir {
		return fmt.Errorf("target %q is reserved", a.Target)
	}
	return nil
}

func markerPath(root string, a Artifact) string {
	return filepath.Join(root, markerDir, a.Name+"-"+a.Version+".sha256")
}

func markerMatches(root string, a Artifact, sum string) bool {
	if sum == "" {
		return false
	}
	if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(a.Target))); err != nil {
		return false
	}
	raw, err := os.ReadFile(markerPath(root, a))
	return err == nil && strings.EqualFold(strings.TrimSpace(string(raw)), sum)
}

func (in *Installer) ensureOne(ctx context.Context, root string, a Artifact, progress func(string)) (string, error) {
	if err := validate(a); err != nil {
		return "", err
	}
	if err := requireHTTPS(a.URL); err != nil {
		return "", err
	}
	want, err := in.expectedSum(ctx, a)
	if err != nil {
		// Offline after a reboot must not lose what is already installed and
		// was verified when it was written.
		if prev := readState(root)[a.Name]; prev.Version == a.Version && markerMatches(root, a, prev.SHA256) {
			progress(fmt.Sprintf("%s already installed (could not re-check its checksum: %v)", a.label(), err))
			return prev.SHA256, nil
		}
		return "", err
	}
	if markerMatches(root, a, want) {
		progress(a.label() + " already installed")
		return want, nil
	}

	progress(fmt.Sprintf("Downloading %s…", a.label()))
	archive, got, err := in.download(ctx, root, a.URL)
	if err != nil {
		return "", err
	}
	defer os.Remove(archive)
	if got != want {
		return "", fmt.Errorf("checksum mismatch: got %s, want %s", got, want)
	}

	progress(fmt.Sprintf("Installing %s…", a.label()))
	staged, err := stage(root, archive, a)
	if err != nil {
		return "", err
	}
	target := filepath.Join(root, filepath.FromSlash(a.Target))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		os.RemoveAll(staged)
		return "", err
	}
	_ = os.Remove(markerPath(root, a))
	if err := os.RemoveAll(target); err != nil {
		os.RemoveAll(staged)
		return "", err
	}
	if err := os.Rename(staged, target); err != nil {
		os.RemoveAll(staged)
		return "", err
	}
	if err := os.WriteFile(markerPath(root, a), []byte(want+"\n"), 0o644); err != nil {
		return "", err
	}
	progress(fmt.Sprintf("Installed %s", a.label()))
	return want, nil
}

func requireHTTPS(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("refusing non-https url %s", u.Redacted())
	}
	return nil
}

func (in *Installer) get(ctx context.Context, raw string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	resp, err := in.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: HTTP %d", req.URL.Redacted(), resp.StatusCode)
	}
	return resp, nil
}

func (in *Installer) expectedSum(ctx context.Context, a Artifact) (string, error) {
	if a.SHA256 != "" {
		return normalizeSum(a.SHA256)
	}
	if a.ChecksumsURL == "" {
		return "", errors.New("no sha256 and no checksums_url")
	}
	if err := requireHTTPS(a.ChecksumsURL); err != nil {
		return "", err
	}
	u, _ := url.Parse(a.URL)
	file := path.Base(u.Path)
	resp, err := in.get(ctx, a.ChecksumsURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksums+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxChecksums {
		return "", errors.New("checksums file is larger than 1 MiB")
	}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 {
			continue
		}
		if path.Base(strings.TrimPrefix(f[1], "*")) == file {
			return normalizeSum(f[0])
		}
	}
	return "", fmt.Errorf("%s is not listed in %s", file, a.ChecksumsURL)
}

func normalizeSum(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if b, err := hex.DecodeString(s); err != nil || len(b) != sha256.Size {
		return "", fmt.Errorf("invalid sha256 %q", s)
	}
	return s, nil
}

// download streams into root/tmp, hashing as it goes, and returns the file
// and its sha256. The caller removes the file.
func (in *Installer) download(ctx context.Context, root, raw string) (string, string, error) {
	resp, err := in.get(ctx, raw)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.ContentLength > maxDownload {
		return "", "", fmt.Errorf("download is %d bytes, over the 1 GiB cap", resp.ContentLength)
	}
	f, err := os.CreateTemp(filepath.Join(root, tmpDir), "download-*")
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxDownload+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxDownload {
		err = errors.New("download is over the 1 GiB cap")
	}
	if err != nil {
		os.Remove(f.Name())
		return "", "", err
	}
	return f.Name(), hex.EncodeToString(h.Sum(nil)), nil
}

// entry is one archive member, tar or zip alike.
type entry struct {
	name     string
	mode     os.FileMode
	kind     byte // '0' file, '5' dir, '2' symlink, '1' hard link; others skipped
	linkname string
	open     func() (io.ReadCloser, error)
}

// stage unpacks the archive under root/tmp and returns the staged path: a
// file when a member is picked, otherwise a directory.
func stage(root, archive string, a Artifact) (string, error) {
	var mode os.FileMode
	if a.Mode != "" {
		m, err := strconv.ParseUint(a.Mode, 8, 32)
		if err != nil || m > 0o7777 {
			return "", fmt.Errorf("invalid mode %q", a.Mode)
		}
		mode = os.FileMode(m).Perm()
	}
	walk, err := opener(archive, a.Format)
	if err != nil {
		return "", err
	}
	if a.Member != "" {
		return stageMember(root, walk, a.Member, mode)
	}
	dir, err := os.MkdirTemp(filepath.Join(root, tmpDir), "stage-*")
	if err != nil {
		return "", err
	}
	if err := extractTree(dir, walk, a.StripComponents); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	_ = os.Chmod(dir, 0o755)
	return dir, nil
}

type walker func(fn func(entry) error) error

func opener(archive, format string) (walker, error) {
	switch format {
	case "tar.gz", "tgz":
		return func(fn func(entry) error) error {
			f, err := os.Open(archive)
			if err != nil {
				return err
			}
			defer f.Close()
			gz, err := gzip.NewReader(f)
			if err != nil {
				return err
			}
			tr := tar.NewReader(gz)
			for {
				h, err := tr.Next()
				if err == io.EOF {
					return nil
				}
				if err != nil {
					return err
				}
				e := entry{name: h.Name, mode: os.FileMode(h.Mode).Perm(), linkname: h.Linkname}
				switch h.Typeflag {
				case tar.TypeReg:
					e.kind = '0'
				case tar.TypeDir:
					e.kind = '5'
				case tar.TypeSymlink:
					e.kind = '2'
				case tar.TypeLink:
					e.kind = '1'
				default:
					continue
				}
				e.open = func() (io.ReadCloser, error) { return io.NopCloser(tr), nil }
				if err := fn(e); err != nil {
					return err
				}
			}
		}, nil
	case "zip":
		return func(fn func(entry) error) error {
			zr, err := zip.OpenReader(archive)
			if err != nil {
				return err
			}
			defer zr.Close()
			for _, zf := range zr.File {
				fi := zf.FileInfo()
				e := entry{name: zf.Name, mode: fi.Mode().Perm(), open: zf.Open}
				switch {
				case fi.Mode()&os.ModeSymlink != 0:
					e.kind = '2'
					rc, err := zf.Open()
					if err != nil {
						return err
					}
					target, err := io.ReadAll(io.LimitReader(rc, 4096))
					rc.Close()
					if err != nil {
						return err
					}
					e.linkname = string(target)
				case fi.IsDir():
					e.kind = '5'
				case fi.Mode().IsRegular():
					e.kind = '0'
				default:
					continue
				}
				if err := fn(e); err != nil {
					return err
				}
			}
			return nil
		}, nil
	default:
		return nil, fmt.Errorf("unsupported format %q", format)
	}
}

// cleanName rejects absolute names and ".." anywhere, and returns the name
// as a clean slash path ("" for the archive root).
func cleanName(name string) (string, error) {
	n := strings.ReplaceAll(name, `\`, "/")
	if path.IsAbs(n) || filepath.IsAbs(name) || filepath.VolumeName(name) != "" {
		return "", fmt.Errorf("archive entry %q has an absolute path", name)
	}
	for _, part := range strings.Split(n, "/") {
		if part == ".." {
			return "", fmt.Errorf("archive entry %q escapes the archive", name)
		}
	}
	n = path.Clean(n)
	if n == "." {
		return "", nil
	}
	return n, nil
}

func strip(name string, n int) string {
	parts := strings.Split(name, "/")
	if len(parts) <= n {
		return ""
	}
	return strings.Join(parts[n:], "/")
}

func stageMember(root string, walk walker, member string, mode os.FileMode) (string, error) {
	want, err := cleanName(member)
	if err != nil || want == "" {
		return "", fmt.Errorf("invalid member %q", member)
	}
	out := ""
	err = walk(func(e entry) error {
		name, err := cleanName(e.name)
		if err != nil {
			return err
		}
		if name != want || e.kind != '0' {
			return nil
		}
		if mode == 0 {
			mode = e.mode
		}
		f, err := os.CreateTemp(filepath.Join(root, tmpDir), "member-*")
		if err != nil {
			return err
		}
		out = f.Name()
		if err := copyEntry(f, e, maxExtracted); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if err := os.Chmod(out, mode); err != nil {
			return err
		}
		return errFound
	})
	if errors.Is(err, errFound) {
		return out, nil
	}
	if out != "" {
		os.Remove(out)
	}
	if err != nil {
		return "", err
	}
	return "", fmt.Errorf("member %q not found in archive", member)
}

var errFound = errors.New("found")

func copyEntry(w io.Writer, e entry, limit int64) error {
	rc, err := e.open()
	if err != nil {
		return err
	}
	defer rc.Close()
	n, err := io.Copy(w, io.LimitReader(rc, limit+1))
	if err != nil {
		return err
	}
	if n > limit {
		return errors.New("archive unpacks to more than the size cap")
	}
	return nil
}

func extractTree(dir string, walk walker, stripN int) error {
	var total int64
	var links []string
	err := walk(func(e entry) error {
		name, err := cleanName(e.name)
		if err != nil {
			return err
		}
		name = strip(name, stripN)
		if name == "" {
			return nil
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := noLinkedParent(dir, name); err != nil {
			return err
		}
		switch e.kind {
		case '5':
			return os.MkdirAll(dst, e.mode|0o700)
		case '0':
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, e.mode|0o600)
			if err != nil {
				return err
			}
			before := total
			cw := &countingWriter{w: f, n: &total}
			err = copyEntry(cw, e, maxExtracted-before)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			return err
		case '2':
			if err := linkInside(name, e.linkname); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			links = append(links, dst)
			return os.Symlink(e.linkname, dst)
		case '1':
			target, err := cleanName(e.linkname)
			if err != nil {
				return err
			}
			target = strip(target, stripN)
			if target == "" {
				return fmt.Errorf("hard link %q has no target", e.name)
			}
			if err := noLinkedParent(dir, target); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			return os.Link(filepath.Join(dir, filepath.FromSlash(target)), dst)
		}
		return nil
	})
	if err != nil {
		return err
	}
	// A chain of individually harmless links (a → ".", b → "a/..") can
	// still resolve outside; check what each one really points at.
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	for _, l := range links {
		resolved, err := filepath.EvalSymlinks(l)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("symlink %s: %w", l, err)
		}
		if resolved != realDir && !strings.HasPrefix(resolved, realDir+string(filepath.Separator)) {
			return fmt.Errorf("symlink %s points outside the archive", strings.TrimPrefix(l, dir+string(filepath.Separator)))
		}
	}
	return nil
}

// linkInside checks a symlink's target lexically: relative, and resolving
// inside the archive from where the link sits.
func linkInside(name, target string) error {
	t := strings.ReplaceAll(target, `\`, "/")
	if t == "" || path.IsAbs(t) || filepath.IsAbs(target) {
		return fmt.Errorf("symlink %q → %q is absolute", name, target)
	}
	resolved := path.Join(path.Dir(name), t)
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return fmt.Errorf("symlink %q → %q points outside the archive", name, target)
	}
	return nil
}

// noLinkedParent refuses to write through a symlink created earlier in the
// same archive, which could otherwise redirect a file outside the root.
func noLinkedParent(dir, name string) error {
	parts := strings.Split(name, "/")
	cur := dir
	for _, p := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, p)
		fi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("archive entry %q goes through a symlink", name)
		}
	}
	return nil
}

type countingWriter struct {
	w io.Writer
	n *int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	*c.n += int64(n)
	return n, err
}

type stateEntry struct {
	Version string `json:"version"`
	Target  string `json:"target"`
	SHA256  string `json:"sha256"`
}

func readState(root string) map[string]stateEntry {
	st := map[string]stateEntry{}
	raw, err := os.ReadFile(filepath.Join(root, markerDir, stateFile))
	if err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	return st
}

func writeState(root string, st map[string]stateEntry) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Join(root, markerDir)
	tmp, err := os.CreateTemp(dir, ".installed-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, stateFile))
}
