//go:build windows

package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode/utf16"
	"unsafe"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigDefaults(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"items":[{"label":"A","exec":"a.exe"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IconSize != 16 {
		t.Errorf("IconSize = %d, want 16", cfg.IconSize)
	}
	if cfg.Theme != "auto" || cfg.Anchor != "taskbar" {
		t.Errorf("defaults not applied: %+v", cfg)
	}
	if cfg.TrayIcon == nil || !*cfg.TrayIcon {
		t.Error("TrayIcon should default to true")
	}
	if got := cfg.Items[0].Show; got != "normal" {
		t.Errorf("Show = %q, want \"normal\"", got)
	}
	if cfg.Items[0].showCmd() != showNormal {
		t.Errorf("showCmd = %d, want %d", cfg.Items[0].showCmd(), showNormal)
	}
}

// trayIcon:false must be distinguishable from "not specified", which is why
// the field is a *bool.
func TestTrayIconExplicitFalse(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"trayIcon":false,"items":[{"label":"A","exec":"a.exe"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TrayIcon == nil || *cfg.TrayIcon {
		t.Error("explicit trayIcon:false was lost")
	}
}

// A syntax error must reach the caller with a line/column, since that is what
// gets rendered into the error menu item.
func TestLoadConfigSyntaxError(t *testing.T) {
	_, err := LoadConfig(writeConfig(t, "{\n  \"items\": [\n    { \"label\": \"A\", }\n  ]\n}"))
	if err == nil {
		t.Fatal("expected a parse error")
	}
	if !strings.Contains(err.Error(), "line ") {
		t.Errorf("error should name a line: %v", err)
	}
}

// The position has to be the one an editor shows: the character at fault, counted
// in characters, or the end of a file that stops too early.
func TestConfigErrorPosition(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"stray character", "{\n  \"items\": [\n    { \"label\": \"A\", }\n  ]\n}", "line 3 col 21"},
		{"first character", "x", "line 1 col 1"},
		{"behind umlauts", `{ "label": "Größe" x }`, "line 1 col 20"},
		{"wrong type", "{\n  \"iconSize\": \"16\"\n}", "line 2 col 18"}, // the end of the value
		{"cut off", "{\n  \"items\": [", "line 2 col 13"},
		{"empty", "", "line 1 col 1"},
	}
	for _, c := range cases {
		_, err := LoadConfig(writeConfig(t, c.body))
		if err == nil || !strings.HasPrefix(err.Error(), c.want+": ") {
			t.Errorf("%s: error %q, want it at %s", c.name, err, c.want)
		}
	}
}

// One closing brace too many ends the config early. What comes after it, here
// the launchers, must not be ignored without a word.
func TestContentAfterTheConfigIsAnError(t *testing.T) {
	_, err := LoadConfig(writeConfig(t, "{\n  \"items\": [{\"label\":\"A\",\"exec\":\"a.exe\"}]\n  },\n  \"launchers\": []\n}"))
	if err == nil || !strings.HasPrefix(err.Error(), "line 3 col 4: ") {
		t.Errorf("error = %v, want one at line 3 col 4", err)
	}
}

func TestLoadConfigMissingFile(t *testing.T) {
	if _, err := LoadConfig(filepath.Join(t.TempDir(), "nope.json")); err == nil {
		t.Fatal("expected an error for a missing config")
	}
}

// Unknown "type" values are skipped rather than fatal. That is what keeps the
// schema forward-compatible with menuApp's special codes: a config written for
// a future build still opens on this one, minus the entries it cannot render.
func TestUnknownTypeIsSkippedNotFatal(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"items":[
		{"label":"Keep","exec":"a.exe"},
		{"label":"Tasks","type":"tasklist"},
		{"label":"Keep2","exec":"b.exe"}
	]}`))
	if err != nil {
		t.Fatalf("unknown type must not fail the load: %v", err)
	}
	if len(cfg.Items) != 2 {
		t.Fatalf("got %d items, want 2: %+v", len(cfg.Items), cfg.Items)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "tasklist") {
		t.Errorf("expected a warning naming the unknown type, got %v", cfg.Warnings)
	}
}

func TestInvalidItemsAreDropped(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"items":[
		{"label":"NoExec"},
		{"exec":"nolabel.exe"},
		{"label":"EmptySub","items":[]},
		{"label":"Good","exec":"good.exe"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Items) != 1 || cfg.Items[0].Label != "Good" {
		t.Fatalf("got %+v, want only the Good entry", cfg.Items)
	}
	if len(cfg.Warnings) != 3 {
		t.Errorf("got %d warnings, want 3: %v", len(cfg.Warnings), cfg.Warnings)
	}
}

// A Microsoft Store app is named by appId instead of exec, and that alone is
// enough to keep the entry -- it must not be dropped as "no exec".
func TestAppIDIsAcceptedWithoutExec(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t,
		`{"items":[{"label":"Photos","appId":"Microsoft.Windows.Photos_8wekyb3d8bbwe!App"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Items) != 1 || cfg.Items[0].AppID != "Microsoft.Windows.Photos_8wekyb3d8bbwe!App" {
		t.Fatalf("appId entry not kept: %+v", cfg.Items)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", cfg.Warnings)
	}
}

// exec and appId say the same thing two ways; giving both is a mistake, and
// appId wins with a warning rather than silently launching the exec.
func TestExecAndAppIDConflictPrefersAppID(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t,
		`{"items":[{"label":"Both","exec":"a.exe","appId":"Some.App_x!App"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Items) != 1 {
		t.Fatalf("entry dropped: %+v", cfg.Items)
	}
	if cfg.Items[0].Exec != "" || cfg.Items[0].AppID != "Some.App_x!App" {
		t.Errorf("appId should win over exec: %+v", cfg.Items[0])
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "appId") {
		t.Errorf("expected a warning about the conflict, got %v", cfg.Warnings)
	}
}

func TestSeparatorsSurviveNormalisation(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"items":[
		{"label":"A","exec":"a.exe"},
		{"type":"separator"},
		{"label":"B","exec":"b.exe"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Items) != 3 || cfg.Items[1].Type != "separator" {
		t.Fatalf("separator lost: %+v", cfg.Items)
	}
	// A separator needs neither a label nor an exec.
	if len(cfg.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", cfg.Warnings)
	}
}

func TestNestedSubmenus(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"items":[
		{"label":"L1","items":[
			{"label":"L2","items":[
				{"label":"Leaf","exec":"deep.exe"}
			]},
			{"type":"separator"},
			{"label":"Sibling","exec":"s.exe"}
		]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	l1 := cfg.Items[0]
	if len(l1.Items) != 3 {
		t.Fatalf("L1 has %d children, want 3", len(l1.Items))
	}
	if l1.Items[0].Items[0].Exec != "deep.exe" {
		t.Errorf("nesting lost at depth 3: %+v", l1.Items[0])
	}
}

// openAll only means anything alongside items -- on a plain exec entry there
// is no submenu for it to prepend an "Open all" to, so it is a no-op flagged
// the same way depth/limit are on the wrong kind of entry.
func TestOpenAllOnlyAppliesToSubmenu(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"items":[
		{"label":"Leaf","exec":"a.exe","openAll":true}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Items) != 1 || !cfg.Items[0].OpenAll {
		t.Fatalf("openAll should survive normalisation even when ignored: %+v", cfg.Items)
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "openAll") {
		t.Errorf("expected a warning naming openAll, got %v", cfg.Warnings)
	}
}

func TestOpenAllSurvivesOnASubmenu(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"items":[
		{"label":"Group","openAll":true,"items":[
			{"label":"A","exec":"a.exe"},
			{"label":"B","exec":"b.exe"}
		]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", cfg.Warnings)
	}
	if !cfg.Items[0].OpenAll {
		t.Error("openAll lost during normalisation")
	}
}

func TestShowAndEnumNormalisation(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{
		"theme":"DARK","anchor":"Cursor","iconSize":999,
		"items":[
			{"label":"Max","exec":"a.exe","show":"MAXIMIZED"},
			{"label":"Min","exec":"b.exe","show":"minimized"},
			{"label":"Bogus","exec":"c.exe","show":"sideways"}
		]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Theme != "dark" || cfg.Anchor != "cursor" {
		t.Errorf("enums not lowercased: %+v", cfg)
	}
	if cfg.IconSize != 64 {
		t.Errorf("IconSize = %d, want clamped to 64", cfg.IconSize)
	}
	if cfg.Items[0].showCmd() != showMaximized {
		t.Errorf("MAXIMIZED not recognised")
	}
	if cfg.Items[1].showCmd() != showMinimized {
		t.Errorf("minimized not recognised")
	}
	if cfg.Items[2].showCmd() != showNormal {
		t.Errorf("bogus show should fall back to normal")
	}
}

func TestBadEnumFallsBackWithWarning(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"theme":"neon","items":[{"label":"A","exec":"a.exe"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Theme != "auto" {
		t.Errorf("Theme = %q, want fallback to \"auto\"", cfg.Theme)
	}
	if len(cfg.Warnings) == 0 {
		t.Error("expected a warning about the unknown theme")
	}
}

func TestExpandEnv(t *testing.T) {
	t.Setenv("TBM_TEST_DIR", `C:\Data\Tools`)
	cases := []struct{ in, want string }{
		{`%TBM_TEST_DIR%\app.exe`, `C:\Data\Tools\app.exe`},
		{`no vars here`, `no vars here`},
		{`%TBM_NOT_SET%\x`, `%TBM_NOT_SET%\x`}, // left visible so a typo is obvious
		{`trailing %`, `trailing %`},
		{``, ``},
		// A percent sign that starts no variable must not swallow the next one.
		{`50% of %TBM_TEST_DIR%`, `50% of C:\Data\Tools`},
		{`https://e.com/a%20b?u=%TBM_TEST_DIR%`, `https://e.com/a%20b?u=C:\Data\Tools`},
		{`%TBM_NOT_SET%TBM_TEST_DIR%`, `%TBM_NOT_SETC:\Data\Tools`},
	}
	windows := kernel32.NewProc("ExpandEnvironmentStringsW")
	for _, c := range cases {
		if got := expandEnv(c.in); got != c.want {
			t.Errorf("expandEnv(%q) = %q, want %q", c.in, got, c.want)
		}
		if c.in == "" {
			continue
		}
		p, buf := utf16Ptr(c.in), make([]uint16, 256)
		windows.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		runtime.KeepAlive(p)
		if got := utf16ToString(buf); got != c.want {
			t.Errorf("Windows expands %q to %q, not %q", c.in, got, c.want)
		}
	}
	// The one difference to Windows: a doubled percent sign is a literal one.
	if got := expandEnv(`100%% sure`); got != `100% sure` {
		t.Errorf("expandEnv(100%%%% sure) = %q", got)
	}
}

func TestExpandEnvAppliedToConfig(t *testing.T) {
	t.Setenv("TBM_TEST_DIR", `C:\Data\Tools`)
	cfg, err := LoadConfig(writeConfig(t,
		`{"items":[{"label":"A","exec":"%TBM_TEST_DIR%\\a.exe","cwd":"%TBM_TEST_DIR%","args":["%TBM_TEST_DIR%\\p"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	it := cfg.Items[0]
	if it.Exec != `C:\Data\Tools\a.exe` {
		t.Errorf("exec = %q", it.Exec)
	}
	if it.Cwd != `C:\Data\Tools` {
		t.Errorf("cwd = %q", it.Cwd)
	}
	if it.Args[0] != `C:\Data\Tools\p` {
		t.Errorf("args[0] = %q", it.Args[0])
	}
}

// Some editors start a file with a BOM, and encoding/json rejects one outright.
// Since the whole point of hot reload is that the file gets edited in whatever
// is at hand, the loader has to cope.
func TestLoadConfigToleratesBOMs(t *testing.T) {
	body := `{"items":[{"label":"A","exec":"a.exe"}]}`

	utf16le := func(s string, order binary.ByteOrder) []byte {
		out := []byte{}
		if order == binary.LittleEndian {
			out = append(out, 0xFF, 0xFE)
		} else {
			out = append(out, 0xFE, 0xFF)
		}
		for _, u := range utf16.Encode([]rune(s)) {
			b := make([]byte, 2)
			order.PutUint16(b, u)
			out = append(out, b...)
		}
		return out
	}

	cases := []struct {
		name string
		raw  []byte
	}{
		{"no BOM", []byte(body)},
		{"UTF-8 BOM", append([]byte{0xEF, 0xBB, 0xBF}, body...)},
		{"UTF-16 LE BOM", utf16le(body, binary.LittleEndian)},
		{"UTF-16 BE BOM", utf16le(body, binary.BigEndian)},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, c.raw, 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if len(cfg.Items) != 1 || cfg.Items[0].Label != "A" {
				t.Errorf("got %+v", cfg.Items)
			}
		})
	}
}

// Non-ASCII labels and paths have to survive the round trip.
func TestLoadConfigHandlesNonASCII(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t,
		`{"items":[{"label":"Übersicht","exec":"C:\\x\\Straßen und Plätze\\Übersicht.xlsx"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Items[0].Exec, `C:\x\Straßen und Plätze\Übersicht.xlsx`; got != want {
		t.Errorf("exec = %q, want %q", got, want)
	}
}

// ansiText encodes a text in Windows-1252, whose letters are the first 256 of
// Unicode, and skips the test where the ANSI code page is another one.
func ansiText(t *testing.T, s string) []byte {
	t.Helper()
	if cp, _, _ := procGetACP.Call(); cp != cpWindows1252 && cp != cpUTF8 {
		t.Skipf("the ANSI code page here is %d", cp)
	}
	b := make([]byte, 0, len(s))
	for _, r := range s {
		b = append(b, byte(r))
	}
	return b
}

// Windows PowerShell's Set-Content and older editors write the ANSI code page.
func TestLoadConfigReadsANSI(t *testing.T) {
	path := writeConfig(t, string(ansiText(t, `{"items":[{"label":"Geräte für Übung","exec":"a.exe"}]}`)))
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Items[0].Label, "Geräte für Übung"; got != want {
		t.Errorf("label = %q, want %q", got, want)
	}
}

// encoding/json drops a key it has no field for without a word, so a typo would
// pass --config-check and do nothing.
func TestUnknownKeysAreReported(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{
		"$schema": "./config.schema.json", "_comment": "mine", "//": "mine, too", "TrayIcon": false, "tryIcon": false,
		"items": [
			{"label":"A","exec":"a.exe","elevatd":true},
			{"label":"S","items":[{"type":"separator"},{"label":"B","exec":"b.exe","tooltip":"T","shw":"hidden"}]}
		],
		"launchers": [{"id":"l","exec":"c.exe","lable":"L"}]
	}`))
	if err != nil {
		t.Fatalf("an unknown key must not fail the file: %v", err)
	}
	want := []string{
		`unknown key "tryIcon", ignored`,
		`[0]: unknown key "elevatd", ignored`,
		`[1].items[1]: unknown key "shw", ignored`,
		`launchers[0]: unknown key "lable", ignored`,
	}
	if !slices.Equal(cfg.Warnings, want) {
		t.Errorf("warnings = %q\nwant %q", cfg.Warnings, want)
	}
	if len(cfg.Items) != 2 || len(cfg.Launchers) != 1 {
		t.Errorf("entries were lost: %d items, %d launchers", len(cfg.Items), len(cfg.Launchers))
	}
}

// A value that is not used as written says so.
func TestIgnoredAndClampedValuesWarn(t *testing.T) {
	cases := map[string]string{
		`{"iconSize":999,"items":[{"label":"A","exec":"a.exe"}]}`:                                         "iconSize: 999 is not between 1 and 64, using 64",
		`{"iconSize":0,"items":[{"label":"A","exec":"a.exe"}]}`:                                           "iconSize: 0 is not between 1 and 64, using 16",
		`{"items":[{"folder":"C:\\X","depth":-1}]}`:                                                       "depth -1 is below the minimum of 1, using 5",
		`{"items":[{"folder":"C:\\X","limit":-1}]}`:                                                       "limit -1 is below the minimum of 1, using 200",
		`{"items":[{"folder":"C:\\X","exec":"a.exe"}]}`:                                                   "both folder and exec/appId given, using folder",
		`{"items":[{"label":"S","appId":"X!Y","items":[{"label":"A","exec":"a.exe"}]}]}`:                  "ignoring exec/appId",
		`{"items":[{"label":"A","exec":"a.exe"}],"launchers":[{"id":"l","exec":"b.exe","confirm":true}]}`: "confirm only applies to a power action",
	}
	for body, want := range cases {
		cfg, err := LoadConfig(writeConfig(t, body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], want) {
			t.Errorf("%s\n  warnings = %q, want one with %q", body, cfg.Warnings, want)
		}
	}
}

// A drive and a network share have no name in their path; the entry used to be
// called "\\".
func TestFolderLabel(t *testing.T) {
	cases := map[string]string{
		`C:\`: `C:\`, `D:`: `D:\`, `C:/`: `C:\`,
		`C:\Data`: `Data`, `C:\Data\`: `Data`, `C:/Data/Repos`: `Repos`, `C:\.config`: `.config`,
		`\\server\share`: `\\server\share`, `\\server\share\`: `\\server\share`, `\\server\share\Projects`: `Projects`,
	}
	for path, want := range cases {
		if got := folderLabel(path); got != want {
			t.Errorf("folderLabel(%q) = %q, want %q", path, got, want)
		}
	}
}

// A warning names the entry by its place in the file, also after an entry
// before it has been skipped.
func TestLauncherWarningsCountSkippedEntries(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, `{"launchers":[{"exec":"no-id.exe"},{"id":"a","exec":"a.exe"},{"id":"a","exec":"b.exe"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 2 || !strings.HasPrefix(cfg.Warnings[1], `launchers[2] ("a"): duplicate id`) {
		t.Errorf("warnings = %q, want the duplicate at launchers[2]", cfg.Warnings)
	}
}

// A config that is locked for a moment, by an editor or a virus scanner, comes
// back without having changed. The error menu must not stay until it does.
func TestReloadRecoversFromALockedConfig(t *testing.T) {
	saved := ui
	t.Cleanup(func() { ui = saved })
	path := writeConfig(t, `{"items":[{"label":"A","exec":"a.exe"}]}`)
	h, err := syscall.CreateFile(utf16Ptr(path), syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	a := newTestApp()
	a.cfgPath = path
	a.reload(true)
	syscall.CloseHandle(h)
	if a.cfgErr == nil {
		t.Fatal("test setup: the locked file could be read")
	}
	a.reload(false)
	if a.cfgErr != nil || len(a.cfg.Items) != 1 {
		t.Errorf("after the lock is gone: error %v, %d items", a.cfgErr, len(a.cfg.Items))
	}
}

// Hot reload hinges entirely on this comparison.
func TestStampDetectsChange(t *testing.T) {
	path := writeConfig(t, `{"items":[]}`)

	first := statStamp(path)
	if !first.ok {
		t.Fatal("stamp should be ok for an existing file")
	}
	if !first.equal(statStamp(path)) {
		t.Error("stamp of an unchanged file must compare equal")
	}

	// A size change is caught regardless of filesystem timestamp resolution.
	if err := os.WriteFile(path, []byte(`{"items":[{"label":"A","exec":"a.exe"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if first.equal(statStamp(path)) {
		t.Error("stamp must differ after the file changed")
	}

	missing := statStamp(filepath.Join(t.TempDir(), "gone.json"))
	if missing.ok {
		t.Error("stamp of a missing file must not be ok")
	}
	if missing.equal(first) {
		t.Error("a missing file must not compare equal to an existing one")
	}
}

// elevated on something that launches nothing itself is ignored, and like every
// other ignored key it says so. A kindExec special is a real target and must not
// warn -- "Environment Variables (System)" elevated is the documented example.
func TestElevatedWarnsWhereItCannotApply(t *testing.T) {
	cases := []struct {
		name string
		body string
		warn bool
	}{
		{"exec", `{"items":[{"label":"A","exec":"a.exe","elevated":true}]}`, false},
		{"exec special", `{"items":[{"special":"environmentVariables","elevated":true}]}`, false},
		{"submenu", `{"items":[{"label":"S","elevated":true,"items":[{"label":"A","exec":"a.exe"}]}]}`, true},
		{"folder", `{"items":[{"label":"F","folder":"C:/Windows","elevated":true}]}`, true},
		{"dynamic special", `{"items":[{"special":"allApps","elevated":true}]}`, true},
		{"power action", `{"items":[{"special":"lock","elevated":true}]}`, true},
		{"power launcher", `{"items":[{"label":"A","exec":"a.exe"}],"launchers":[{"id":"l","special":"lock","elevated":true}]}`, true},
		{"exec launcher", `{"items":[{"label":"A","exec":"a.exe"}],"launchers":[{"id":"l","exec":"a.exe","elevated":true}]}`, false},
		{"folder in exec", `{"items":[{"label":"F","exec":"C:/Windows","elevated":true}]}`, true},
		{"URL", `{"items":[{"label":"U","exec":"https://example.com/","elevated":true}]}`, true},
		{"settings page", `{"items":[{"special":"windowsUpdate","elevated":true}]}`, true},
		{"URL launcher", `{"items":[{"label":"A","exec":"a.exe"}],"launchers":[{"id":"l","exec":"https://example.com/","elevated":true}]}`, true},
		{"Store app", `{"items":[{"label":"T","appId":"Microsoft.WindowsTerminal_8wekyb3d8bbwe!App","elevated":true}]}`, false},
	}
	for _, c := range cases {
		cfg, err := LoadConfig(writeConfig(t, c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := false
		for _, w := range cfg.Warnings {
			if strings.Contains(w, "elevated") {
				got = true
			}
		}
		if got != c.warn {
			t.Errorf("%s: elevated warning = %v, want %v (warnings: %q)", c.name, got, c.warn, cfg.Warnings)
		}
	}
}
