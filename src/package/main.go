// Command package builds the release packages from what build.cmd left in the project directory: in dist/, one zip per
// architecture and SHA256SUMS.txt over them. dist\package.cmd runs it. It is a Go program so that packaging, like
// building, needs nothing but Go.
package main

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// name is how the executables and the archives are called.
const name = "TaskbarMenu"

var architectures = []string{"amd64", "arm64"}

// files are packed as they are, besides the executable and readme.txt.
var files = []string{"config.example.json", "config.schema.json", "LICENSE", "LICENSES-third-party.txt"}

// file is one file of a package.
type file struct {
	name    string
	content []byte
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run() error {
	content, err := os.ReadFile("VERSION")
	if err != nil {
		return err
	}
	version := strings.TrimSpace(string(content))
	if version == "" {
		return errors.New("VERSION is empty")
	}
	modified, err := commitTime()
	if err != nil {
		return err
	}

	// No archive of an earlier run may stay: it could be of another version.
	old, err := filepath.Glob("dist/" + name + "-*.zip")
	if err != nil {
		return err
	}
	for _, path := range append(old, "dist/SHA256SUMS.txt") {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}

	var sums strings.Builder
	for _, arch := range architectures {
		content, err := contents(arch)
		if err != nil {
			return err
		}
		archive := fmt.Sprintf("%s-%s-%s.zip", name, version, arch)
		path := filepath.Join("dist", archive)
		root := "Taskbar Menu" // without the version, so that an update can be copied over the old folder
		if err := write(path, root, content, modified); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := check(path, root, content); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(data), archive)
		fmt.Println("Packaged", path)
	}
	return os.WriteFile("dist/SHA256SUMS.txt", []byte(sums.String()), 0o644)
}

// commitTime is the time all files in the archives get, so that the same commit always gives the same archives.
func commitTime() (time.Time, error) {
	seconds := os.Getenv("SOURCE_DATE_EPOCH")
	if seconds == "" {
		out, err := exec.Command("git", "log", "-1", "--format=%ct").Output()
		if err != nil {
			return time.Now().UTC(), nil // not a git checkout
		}
		seconds = strings.TrimSpace(string(out))
	}
	unix, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("the time of the commit: %w", err)
	}
	return time.Unix(unix, 0).UTC(), nil
}

// contents reads the files of one package, sorted by name.
func contents(arch string) ([]file, error) {
	built := name + "-" + arch + ".exe"
	exe, err := os.ReadFile(built)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s is not here; run build.cmd first", built)
	}
	if err != nil {
		return nil, err
	}
	readme, err := os.ReadFile("dist/readme.txt")
	if err != nil {
		return nil, err
	}
	// CRLF line ends, whichever the checkout has
	readme = bytes.ReplaceAll(readme, []byte("\r\n"), []byte("\n"))
	readme = bytes.ReplaceAll(readme, []byte("\n"), []byte("\r\n"))

	list := []file{{name + ".exe", exe}, {"readme.txt", readme}}
	for _, f := range files {
		content, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		list = append(list, file{f, content})
	}
	slices.SortFunc(list, func(a, b file) int { return strings.Compare(a.name, b.name) })
	return list, nil
}

// write packs the files into a new archive, all in the directory root.
func write(path, root string, content []file, modified time.Time) (err error) {
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()

	w := zip.NewWriter(out)
	w.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, flate.BestCompression)
	})
	for _, f := range content {
		entry, err := w.CreateHeader(&zip.FileHeader{Name: root + "/" + f.name, Method: zip.Deflate, Modified: modified})
		if err != nil {
			return err
		}
		if _, err := entry.Write(f.content); err != nil {
			return err
		}
	}
	return w.Close()
}

// check reads an archive back: it has to hold exactly the given files, with their content.
func check(path, root string, content []file) error {
	r, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer r.Close()
	if len(r.File) != len(content) {
		return fmt.Errorf("has %d files, not %d", len(r.File), len(content))
	}
	for i, f := range content {
		entry := r.File[i]
		if want := root + "/" + f.name; entry.Name != want {
			return fmt.Errorf("has %s where %s should be", entry.Name, want)
		}
		in, err := entry.Open()
		if err != nil {
			return err
		}
		got, err := io.ReadAll(in)
		in.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", entry.Name, err)
		}
		if !bytes.Equal(got, f.content) {
			return fmt.Errorf("%s has the wrong content", entry.Name)
		}
	}
	return nil
}
