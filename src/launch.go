//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	errorCancelled     = syscall.Errno(1223) // ERROR_CANCELLED: user dismissed UAC
	errorNoAssociation = syscall.Errno(1155) // ERROR_NO_ASSOCIATION: also what an unregistered verb gives
)

// appsFolderPrefix is the shell moniker that turns an AppUserModelID into
// something ShellExecuteEx can launch. A Microsoft Store (packaged) app has no
// .exe to point at, but ShellExecuteEx resolves "shell:AppsFolder\<AUMID>" to
// the app's activation the same way Start does.
const appsFolderPrefix = `shell:AppsFolder\`

// launchTarget is what ShellExecuteEx is handed as lpFile: the exec path, or a
// Store app's AppsFolder moniker built from its AppUserModelID.
func launchTarget(n *node) string {
	if n.appID != "" {
		return appsFolderPrefix + n.appID
	}
	return n.exec
}

// launch starts one menu entry.
//
// ShellExecuteExW covers everything a single entry can ask for: a null verb
// invokes the registered default handler, so an .xlsx opens in Excel, a folder
// in Explorer, an https:// URL in the browser and a Store app's AppsFolder
// moniker its activation, all with no special-casing here; "runas" elevates;
// nShow carries the window state; lpDirectory the working directory.
//
// owner is the window the UAC prompt belongs to; Windows uses it to decide that
// the prompt answers something the user just did and may take the foreground,
// rather than flashing on the taskbar. 0 is fine where there is no window (the
// --launch shim, which is itself the foreground process at that point).
//
// asAdmin is the Ctrl+Shift+click request: run this entry elevated even though
// its config does not say so. Either way of asking is dropped for a target that
// can never be elevated (see canElevate), which then simply opens as it would on
// a plain click.
func launch(n *node, owner syscall.Handle, asAdmin bool) error {
	elevate := wantsElevation(n, asAdmin)
	verb := (*uint16)(nil)
	if elevate {
		verb = utf16Ptr("runas")
	}
	target := launchTarget(n)
	file := utf16Ptr(target)
	params := (*uint16)(nil)
	if len(n.args) > 0 {
		params = utf16Ptr(quoteArgs(n.args))
	}
	dir := utf16Ptr(n.cwd)

	var sei SHELLEXECUTEINFOW
	sei.Size = uint32(unsafe.Sizeof(sei))
	sei.Mask = seeMaskNoAsync | seeMaskFlagNoUI
	sei.Wnd = owner
	sei.Verb = verb
	sei.File = file
	sei.Parameters = params
	sei.Directory = dir
	sei.Show = n.show

	ok, errno := shellExecute(&sei)

	runtime.KeepAlive(verb)
	runtime.KeepAlive(file)
	runtime.KeepAlive(params)
	runtime.KeepAlive(dir)

	switch {
	case ok:
		return nil
	case errno == errorCancelled:
		return nil // cancelling the UAC prompt is not a failure worth reporting
	case elevate && errno == errorNoAssociation:
		// The file type has no "runas" verb -- a document, typically. Windows
		// words this as "no application is associated", which is true but
		// reads as if the file could not be opened at all. Say what actually
		// went wrong. Deliberately no quiet retry without elevation: whoever
		// asked for admin rights would then work on believing they had them.
		return fmt.Errorf("%s: %s", target, ui.LaunchCannotElevate)
	default:
		return fmt.Errorf("%s: %w", target, errno)
	}
}

// wantsElevation reports whether a launch goes through the UAC prompt: the
// config or the click asked for it, and the target is something to elevate.
func wantsElevation(n *node, asAdmin bool) bool {
	return (n.elevated || asAdmin) && canElevate(n)
}

// canElevate reports whether running a target as administrator means anything,
// which decides whether a request to do so is followed or the entry opens as
// usual.
//
// What is ruled out is what Windows cannot elevate at all: a folder (Explorer
// always runs unelevated), a URL or other URI such as ms-settings: (the handler
// is the browser or a broker, never the URI itself) and a shell namespace path
// like ::{CLSID} or shell:RecycleBinFolder. Everything else is tried, a Store
// app included: some declare elevation support (Windows Terminal), and for a
// target that has no runas verb after all -- a document -- launch reports it
// rather than guessing from the extension here.
func canElevate(n *node) bool {
	if n.appID != "" {
		return true
	}
	t := n.exec
	if t == "" || strings.HasPrefix(t, "::") || hasURIScheme(t) {
		return false
	}
	if !shareReachable(t) {
		return true // unknown, and not worth freezing the menu to find out
	}
	if fi, err := os.Stat(t); err == nil && fi.IsDir() {
		return false
	}
	return true
}

// hasURIScheme reports whether s starts with a URI scheme ("https:",
// "ms-settings:", "shell:"). A scheme is at least two characters, which is what
// tells it apart from a drive letter ("C:").
func hasURIScheme(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		case c == ':':
			return i >= 2
		default:
			return false
		}
	}
	return false
}

// launcherNode adapts a config Launcher to the node launch() consumes. Only the
// launch-relevant fields matter here -- no icon extraction or command id, since
// nothing is drawn.
func launcherNode(l Launcher) *node {
	n := &node{
		exec:     l.Exec,
		appID:    l.AppID,
		args:     l.Args,
		cwd:      l.Cwd,
		elevated: l.Elevated,
		show:     l.showCmd(),
	}
	// A power launcher has no target to hand ShellExecuteEx; it carries the
	// built-in instead, which runLaunch calls directly. app is the zero
	// appState here -- that is correct, since the shim has no window to own the
	// confirmation dialog.
	if l.Special != "" {
		n.action = app.powerAction(l.Special, l.confirms())
	}
	return n
}

// runLaunch is the --launch shim. It loads the config, resolves the launcher by
// id (or label), starts it, and returns an exit code. It creates no window and
// returns immediately, which is what keeps the pinned shortcut from turning into
// a running-app taskbar button -- the same behaviour the old VB launchers got
// from being windowless winexe stubs, now native on AMD64 and ARM64.
//
// It runs silently: this path is triggered by a taskbar click, so failures go to
// the TASKBARMENU_LOG sink rather than a console or a dialog.
func runLaunch(opts options) int {
	coInitialize() // ShellExecuteEx on a shell:AppsFolder target needs COM up
	// Localized for the confirmation dialog and so a launcher found by its
	// default label matches the label the menu shows.
	cfg, _, err := loadConfigLocalized(defaultConfigPath(opts.cfgPath), exeDirOrEmpty())
	if err != nil {
		logf("launch: %v", err)
		return 1
	}
	l, ok := findLauncher(cfg, opts.launch)
	if !ok {
		logf("launch: no launcher %q", opts.launch)
		return 1
	}
	n := launcherNode(l)
	// A built-in never reaches ShellExecuteEx. It may still put a confirmation
	// dialog on screen, which is fine from this windowless shim: it is a plain
	// modal with no owner, and no menu is up to fight it for the input queue.
	if n.action != nil {
		n.action()
		return 0
	}
	// asAdmin stays false: Ctrl+Shift+click on a pinned launcher is handled by
	// Explorer, which starts this shim elevated, and the target inherits that.
	if err := launch(n, 0, false); err != nil {
		logf("launch %q: %v", opts.launch, err)
		return 1
	}
	return 0
}

// findProgram returns the full path of a program named without one, looking
// where ShellExecuteEx does: along the search path, then in the App Paths
// registry key, which is how "firefox.exe" starts without being on the PATH. It
// returns "" for anything that is not a bare name, and for a program that is not
// there.
func findProgram(name string) string {
	if name == "" || strings.ContainsAny(name, `\/:`) {
		return ""
	}
	names := []string{name}
	if filepath.Ext(name) == "" {
		names = []string{name + ".com", name + ".exe", name + ".bat", name + ".cmd"}
	}
	alias := ""
	for _, n := range names {
		p := searchPath(n)
		if p == "" {
			continue
		}
		if fi, err := os.Lstat(p); err != nil || fi.Size() > 0 {
			return p
		}
		// An app execution alias, like the wt.exe in WindowsApps: an empty file
		// that starts, but holds no icon. App Paths may know the real program.
		alias = p
	}
	for _, n := range names {
		if p := appPath(n); p != "" {
			return p
		}
	}
	return alias
}

// quoteArgs joins arguments into a single command line.
//
// The array form in config.json exists so paths with spaces cannot be
// mis-escaped by hand; this is where that array becomes the string
// CommandLineToArgvW will split back into the same pieces.
func quoteArgs(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = quoteArg(a)
	}
	return strings.Join(parts, " ")
}

// quoteArg applies the CommandLineToArgvW escaping rules: backslashes are only
// special immediately before a quote, where they must be doubled.
func quoteArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n\v\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); {
		slashes := 0
		for i < len(s) && s[i] == '\\' {
			slashes++
			i++
		}
		switch {
		case i == len(s):
			// Trailing backslashes would escape the closing quote.
			b.WriteString(strings.Repeat(`\`, slashes*2))
		case s[i] == '"':
			b.WriteString(strings.Repeat(`\`, slashes*2+1))
			b.WriteByte('"')
			i++
		default:
			b.WriteString(strings.Repeat(`\`, slashes))
			b.WriteByte(s[i])
			i++
		}
	}
	b.WriteByte('"')
	return b.String()
}

// openPath hands a path to the shell with the default verb. Used for the
// "Edit config" command and the config-error item.
func openPath(path string) error {
	p := utf16Ptr(path)
	var sei SHELLEXECUTEINFOW
	sei.Size = uint32(unsafe.Sizeof(sei))
	sei.Mask = seeMaskNoAsync | seeMaskFlagNoUI
	sei.File = p
	sei.Show = swShowNormal
	ok, errno := shellExecute(&sei)
	runtime.KeepAlive(p)
	if !ok {
		return errno
	}
	return nil
}
