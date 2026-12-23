//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"unsafe"
)

var (
	procCommandLineToArgvW = shell32.NewProc("CommandLineToArgvW")
	procLocalFree          = kernel32.NewProc("LocalFree")
)

// commandLineToArgv runs a parameter string through the same parser the C
// runtime and most applications use, so the quoting rules are verified against
// Windows itself rather than against my reading of the documentation.
//
// A program name is prepended and dropped again because argv[0] follows
// different, looser quoting rules -- and ShellExecuteEx's lpParameters never
// contains argv[0] anyway.
func commandLineToArgv(params string) ([]string, error) {
	line := "prog.exe"
	if params != "" {
		line += " " + params
	}
	p, err := syscall.UTF16PtrFromString(line)
	if err != nil {
		return nil, err
	}
	var argc int32
	r, _, e := procCommandLineToArgvW.Call(uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&argc)))
	runtime.KeepAlive(p)
	if r == 0 {
		return nil, e
	}
	defer procLocalFree.Call(r)

	argv := unsafe.Slice(winPtr[*uint16](r), int(argc))
	out := make([]string, 0, argc)
	for _, s := range argv {
		out = append(out, utf16PtrToString(s))
	}
	return out[1:], nil
}

// The array form of "args" in config.json exists precisely so that quoting is
// not the user's problem. These cases are the CommandLineToArgvW rules: a
// backslash is only special immediately before a quote.
func TestQuoteArg(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`-profile`, `-profile`},
		{`simple`, `simple`},
		{``, `""`}, // an empty argument must survive as an empty argument
		{`has space`, `"has space"`},
		{`C:\Program Files\Mozilla Firefox\firefox.exe`, `"C:\Program Files\Mozilla Firefox\firefox.exe"`},
		{`C:\Data\Profiles\x`, `C:\Data\Profiles\x`}, // no space: no quoting needed
		{`C:\my dir\`, `"C:\my dir\\"`},              // trailing slash doubled inside quotes
		{`a"b`, `"a\"b"`},
		{`say "hi"`, `"say \"hi\""`},
		{`back\\slash`, `back\\slash`},
		{`in a\\dir`, `"in a\\dir"`}, // slashes not before a quote stay as-is
		{"tab\there", "\"tab\there\""},
	}
	for _, c := range cases {
		if got := quoteArg(c.in); got != c.want {
			t.Errorf("quoteArg(%q)\n got  %q\n want %q", c.in, got, c.want)
		}
	}
}

// A Store app is launched through the AppsFolder moniker built from its
// AppUserModelID; a plain entry is launched by its exec path unchanged.
func TestLaunchTarget(t *testing.T) {
	if got := launchTarget(&node{exec: `C:\Windows\notepad.exe`}); got != `C:\Windows\notepad.exe` {
		t.Errorf("exec target = %q", got)
	}
	got := launchTarget(&node{appID: "Microsoft.Windows.Photos_8wekyb3d8bbwe!App"})
	want := `shell:AppsFolder\Microsoft.Windows.Photos_8wekyb3d8bbwe!App`
	if got != want {
		t.Errorf("appId target = %q, want %q", got, want)
	}
}

func TestQuoteArgs(t *testing.T) {
	got := quoteArgs([]string{"-profile", `C:\Data\Profiles\firefox secondary1`, "-no-remote"})
	want := `-profile "C:\Data\Profiles\firefox secondary1" -no-remote`
	if got != want {
		t.Errorf("quoteArgs\n got  %q\n want %q", got, want)
	}
	if quoteArgs(nil) != "" {
		t.Errorf("quoteArgs(nil) should be empty")
	}
}

// A round trip through the documented escaping rules: whatever quoteArg
// produces, CommandLineToArgvW must split back into the original strings.
func TestQuoteArgsRoundTrip(t *testing.T) {
	inputs := [][]string{
		{`plain`},
		{`with space`, `other`},
		{`C:\Program Files\App\app.exe`, `--flag=a b`},
		{`quote"inside`},
		{`trailing\`, `slash\\`},
		{`C:\dir with space\`},
		{``, `after empty`},
	}
	for _, args := range inputs {
		line := quoteArgs(args)
		got, err := commandLineToArgv(line)
		if err != nil {
			t.Fatalf("CommandLineToArgvW(%q): %v", line, err)
		}
		if len(got) != len(args) {
			t.Errorf("%q -> %q: got %d args, want %d", args, line, len(got), len(args))
			continue
		}
		for i := range args {
			if got[i] != args[i] {
				t.Errorf("%q -> %q: arg %d = %q, want %q", args, line, i, got[i], args[i])
			}
		}
	}
}

// A drive letter is a one-character "scheme" and must not count, or every
// absolute path would be taken for a URI and lose Ctrl+Shift elevation.
func TestHasURIScheme(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{`https://example.com/`, true},
		{`ms-settings:display`, true},
		{`shell:RecycleBinFolder`, true},
		{`shell:AppsFolder\Microsoft.WindowsTerminal_8wekyb3d8bbwe!App`, true},
		{`C:\Windows\System32\cmd.exe`, false},
		{`c:/tools/x.exe`, false},
		{`notepad.exe`, false},
		{`\\server\share\tool.exe`, false},
		{`::{20D04FE0-3AEA-1069-A2D8-08002B30309D}`, false}, // no scheme; canElevate catches it
		{`1http:x`, false},
		{``, false},
	}
	for _, c := range cases {
		if got := hasURIScheme(c.in); got != c.want {
			t.Errorf("hasURIScheme(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// canElevate decides what Ctrl+Shift+click elevates. A folder, a URI and a
// shell namespace path open as usual; anything that might have a runas verb is
// tried, including a path that does not exist (yet) or is found via PATH.
func TestCanElevate(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "tool.exe")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		n    *node
		want bool
	}{
		{"executable", &node{exec: file}, true},
		{"on PATH", &node{exec: "cmd.exe"}, true},
		{"Store app", &node{appID: "Microsoft.WindowsTerminal_8wekyb3d8bbwe!App"}, true},
		{"folder", &node{exec: dir}, false},
		{"URL", &node{exec: "https://example.com/"}, false},
		{"settings page", &node{exec: "ms-settings:display"}, false},
		{"shell moniker", &node{exec: "shell:RecycleBinFolder"}, false},
		{"CLSID path", &node{exec: "::{20D04FE0-3AEA-1069-A2D8-08002B30309D}"}, false},
		{"nothing", &node{}, false},
	}
	for _, c := range cases {
		if got := canElevate(c.n); got != c.want {
			t.Errorf("%s: canElevate = %v, want %v", c.name, got, c.want)
		}
	}
}

// appPathsOnlyProgram returns a program that is installed here and is found
// through the App Paths registry key alone, as most browsers are.
func appPathsOnlyProgram(t *testing.T) (name, path string) {
	t.Helper()
	for _, name := range []string{"msedge.exe", "chrome.exe", "firefox.exe", "excel.exe", "wmplayer.exe", "iexplore.exe"} {
		if path := appPath(name); path != "" && searchPath(name) == "" {
			return name, path
		}
	}
	t.Skip("no such program is installed here")
	return "", ""
}

// ShellExecuteEx finds more than what is on the PATH, and so must what predicts
// it: the icon and --config-check.
func TestFindProgram(t *testing.T) {
	cmd := expandEnv(`%SystemRoot%\System32\cmd.exe`)
	for _, name := range []string{"cmd", "cmd.exe", "CMD.EXE"} {
		if got := findProgram(name); !samePath(got, cmd) {
			t.Errorf("findProgram(%q) = %q, want %q", name, got, cmd)
		}
	}
	for _, s := range []string{"", cmd, `.\cmd.exe`, "tools/cmd.exe", "C:cmd.exe", "https://example.com/", "no-such-program-here", "no-such-program-here.exe"} {
		if got := findProgram(s); got != "" {
			t.Errorf("findProgram(%q) = %q, want nothing", s, got)
		}
	}
	name, path := appPathsOnlyProgram(t)
	for _, n := range []string{name, name[:len(name)-len(".exe")]} {
		if got := findProgram(n); !samePath(got, path) {
			t.Errorf("findProgram(%q) = %q, want %q", n, got, path)
		}
	}
}

// "elevated" in the config and Ctrl+Shift+click follow the same rule: a folder
// or a URL cannot be elevated and opens as usual.
func TestWantsElevation(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		name             string
		n                *node
		asAdmin, elevate bool
	}{
		{"program", &node{exec: "cmd.exe"}, false, false},
		{"program, Ctrl+Shift", &node{exec: "cmd.exe"}, true, true},
		{"program, configured", &node{exec: "cmd.exe", elevated: true}, false, true},
		{"folder, Ctrl+Shift", &node{exec: dir}, true, false},
		{"folder, configured", &node{exec: dir, elevated: true}, false, false},
		{"URL, configured", &node{exec: "https://example.com/", elevated: true}, false, false},
		{"settings page, configured", &node{exec: "ms-settings:display", elevated: true}, false, false},
	} {
		if got := wantsElevation(c.n, c.asAdmin); got != c.elevate {
			t.Errorf("%s: %v, want %v", c.name, got, c.elevate)
		}
	}
}

// "Open config.json" on a fresh install, where there is no config.json yet. The
// caller can only report what it is told.
func TestOpenPathReportsAMissingFile(t *testing.T) {
	err := openPath(filepath.Join(t.TempDir(), "config.json"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("error = %v, want file not found", err)
	}
}
