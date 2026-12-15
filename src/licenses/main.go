// Command licenses writes the license texts of everything that is compiled into TaskbarMenu.exe: Go, and the Go
// modules it uses. Their licenses ask for that where the executable is distributed. build.cmd runs this before
// building; a module without a license file is an error, so a new dependency can't go unnoticed.
//
//	go run ./src/licenses LICENSES-third-party.txt
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const command = "./src"

// platforms are the operating systems the executable is built for; each can need other modules.
var platforms = []string{"windows"}

const intro = `TaskbarMenu.exe contains the software listed here, under the licenses that follow.
Taskbar Menu's own license is in the file LICENSE.
`

var separator = strings.Repeat("=", 78)

// component is something compiled into the executable.
type component struct {
	title, url, dir string
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: licenses FILE")
		os.Exit(2)
	}
	if err := run(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "licenses:", err)
		os.Exit(1)
	}
}

func run(path string) error {
	list, err := components()
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString(intro)
	for _, c := range list {
		text, err := licenseText(c.dir)
		if err != nil {
			return fmt.Errorf("%s: %w", c.title, err)
		}
		fmt.Fprintf(&b, "\n%s\n%s\n%s\n%s\n\n%s\n", separator, c.title, c.url, separator, text)
	}
	if old, err := os.ReadFile(path); err == nil && normalize(old)+"\n" == b.String() {
		return nil // keeps the file's time
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// components returns Go and the modules whose packages the command imports, directly or not. go.mod would also list
// modules that only tests or other platforms need.
func components() ([]component, error) {
	root, err := goOutput(platforms[0], "env", "GOROOT")
	if err != nil {
		return nil, err
	}
	root = strings.TrimSpace(root)
	// Go's version isn't named: the file would then change with every Go release, and its license doesn't.
	list := []component{{"Go: runtime and standard library", "https://go.dev", root}}

	var lines []string
	for _, platform := range platforms {
		out, err := goOutput(platform, "list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}}\t{{.Version}}\t{{.Dir}}{{end}}{{end}}",
			command)
		if err != nil {
			return nil, err
		}
		lines = append(lines, strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")...)
	}
	slices.Sort(lines)
	for _, line := range slices.Compact(lines) {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 3 || f[2] == "" {
			return nil, fmt.Errorf("unexpected output of go list: %q", line)
		}
		list = append(list, component{f[0] + " " + f[1], "https://pkg.go.dev/" + f[0] + "@" + f[1], f[2]})
	}
	return list, nil
}

// goOutput runs the go command for a platform.
func goOutput(platform string, args ...string) (string, error) {
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "GOOS="+platform, "GOARCH=amd64", "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go %s: %w\n%s", args[0], err, stderr.String())
	}
	return string(out), nil
}

// licenseText returns the texts of all license and notice files in dir.
func licenseText(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var texts []string
	licensed := false
	for _, e := range entries {
		name := strings.ToUpper(e.Name())
		license := strings.HasPrefix(name, "LICENSE") || strings.HasPrefix(name, "LICENCE") || strings.HasPrefix(name, "COPYING")
		if e.IsDir() || !license && !strings.HasPrefix(name, "NOTICE") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return "", err
		}
		texts = append(texts, normalize(b))
		licensed = licensed || license
	}
	if !licensed {
		return "", errors.New("no license file in " + dir)
	}
	return strings.Join(texts, "\n\n"), nil
}

// normalize gives a text LF line ends and no empty lines around it.
func normalize(b []byte) string {
	return strings.Trim(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
}
