package agyapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"openmini/internal/backend"
)

// The service answers only clients it considers current. A request with an
// identity it no longer supports gets this text as its "reply", for every
// model, and the model list it returns leaves the newest models out. So
// agyapi presents itself the way the installed agy does, built afresh from
// that agy, instead of a fixed string that goes stale when agy updates.

// outdatedReply is the start of the text the service sends instead of an
// answer when it refuses the client's version.
const outdatedReply = "This version of Antigravity is no longer supported"

var errOutdated = errors.New("the Antigravity service refused openmini's client identity as outdated")

// agyUserAgent is the User-Agent the agy CLI sends, built from the installed
// agy: its version, this OS and architecture, and its build number (cl).
func agyUserAgent(bin string) (string, error) {
	ver, err := agyVersion(bin)
	if err != nil {
		return "", err
	}
	ua := fmt.Sprintf("antigravity/cli/%s (aidev_client; os_type=%s; arch=%s", ver, runtime.GOOS, runtime.GOARCH)
	if cl := agyBuild(bin); cl != "" {
		ua += "; cl=" + cl // without it the service hides some models
	}
	return ua + "; auth_method=consumer)", nil
}

var versionRe = regexp.MustCompile(`\b\d+\.\d+\.\d+\b`)

// agyVersion asks agy for its version.
func agyVersion(bin string) (string, error) {
	cmd := exec.Command(bin, "--version")
	backend.PrepareAgy(cmd)
	cmd.Dir = os.TempDir()
	out, err := cmd.Output()
	if v := versionRe.FindString(string(out)); v != "" {
		return v, nil
	}
	if err == nil {
		err = fmt.Errorf("no version in %q", strings.TrimSpace(string(out)))
	}
	return "", fmt.Errorf("agy --version: %v", err)
}

// buildMarker precedes the build number in the source paths agy carries.
var buildMarker = []byte("google_src/files/")

// buildCache remembers the build number found in one agy executable, keyed by
// its size and modification time, so the executable is read again only after
// it changed.
type buildCache struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
	Build string `json:"build"`
}

var buildCacheFile = filepath.Join("data", "agy-build.json")

// agyBuild returns the build number compiled into the agy executable, or ""
// when it cannot be found.
func agyBuild(bin string) string {
	path, err := exec.LookPath(bin)
	if err != nil {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	var c buildCache
	if b, err := os.ReadFile(buildCacheFile); err == nil && json.Unmarshal(b, &c) == nil &&
		c.Path == path && c.Size == fi.Size() && c.MTime == fi.ModTime().Unix() {
		return c.Build
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	build := scanBuild(f)
	c = buildCache{Path: path, Size: fi.Size(), MTime: fi.ModTime().Unix(), Build: build}
	if b, err := json.Marshal(c); err == nil {
		os.MkdirAll(filepath.Dir(buildCacheFile), 0755)
		os.WriteFile(buildCacheFile, b, 0644)
	}
	return build
}

// scanBuild finds the first build number after buildMarker in r, reading it
// in chunks with an overlap so a marker split across two reads is still seen.
func scanBuild(r io.Reader) string {
	const chunk = 4 << 20
	const keep = 64
	buf := make([]byte, 0, chunk+keep)
	tmp := make([]byte, chunk)
	for {
		n, err := r.Read(tmp)
		buf = append(buf, tmp[:n]...)
		for from := 0; ; {
			i := bytes.Index(buf[from:], buildMarker)
			if i < 0 {
				break
			}
			j := from + i + len(buildMarker)
			k := j
			for k < len(buf) && buf[k] >= '0' && buf[k] <= '9' {
				k++
			}
			if k > j && k < len(buf) {
				return string(buf[j:k])
			}
			from = j
		}
		if err != nil {
			return ""
		}
		if len(buf) > keep {
			buf = append(buf[:0], buf[len(buf)-keep:]...)
		}
	}
}
