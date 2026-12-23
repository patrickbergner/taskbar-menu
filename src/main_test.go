//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

func TestParseArgs(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		o, err := parseArgs(nil)
		if err != nil {
			t.Fatal(err)
		}
		if o.cfgPath != "" || o.background {
			t.Errorf("unexpected defaults: %+v", o)
		}
	})

	t.Run("config and background", func(t *testing.T) {
		o, err := parseArgs([]string{"--config", `C:\x\my.json`, "--background"})
		if err != nil {
			t.Fatal(err)
		}
		if o.cfgPath != `C:\x\my.json` {
			t.Errorf("cfgPath = %q", o.cfgPath)
		}
		if !o.background {
			t.Error("background not set")
		}
	})

	t.Run("short forms", func(t *testing.T) {
		o, err := parseArgs([]string{"-c", "a.json", "-b"})
		if err != nil || o.cfgPath != "a.json" || !o.background {
			t.Errorf("o = %+v, err = %v", o, err)
		}
	})

	t.Run("icon helpers", func(t *testing.T) {
		o, err := parseArgs([]string{"--list-icons", `C:\a.dll`})
		if err != nil || o.listIcons != `C:\a.dll` {
			t.Errorf("o = %+v, err = %v", o, err)
		}
		o, err = parseArgs([]string{"--pick-icon", `C:\a.dll`})
		if err != nil || o.pickIcon != `C:\a.dll` {
			t.Errorf("o = %+v, err = %v", o, err)
		}
	})

	t.Run("missing value", func(t *testing.T) {
		if _, err := parseArgs([]string{"--config"}); err == nil {
			t.Error("expected an error when --config has no value")
		}
	})

	t.Run("unknown flag", func(t *testing.T) {
		if _, err := parseArgs([]string{"--nope"}); err == nil {
			t.Error("expected an error for an unknown flag")
		}
	})
}

// The cursor position travels from the launching process to the resident
// server packed into a WPARAM/LPARAM pair. Monitors placed left of or above the
// primary have negative coordinates, so the packing has to be sign-preserving.
func TestCursorPackingRoundTrip(t *testing.T) {
	cases := []POINT{
		{0, 0},
		{640, 1420},
		{2559, 1439},
		{-1200, 1000},  // monitor to the left of primary
		{100, -800},    // monitor above primary
		{-1920, -1080}, // both
	}
	for _, pt := range cases {
		wp := uintptr(uint32(pt.X))
		lp := uintptr(uint32(pt.Y))
		got := POINT{X: int32(uint32(wp)), Y: int32(uint32(lp))}
		if got != pt {
			t.Errorf("packing round trip: %+v -> %+v", pt, got)
		}
	}
}

// The flat slice is what WM_DRAWITEM uses to find its node, via dwItemData.
// Zero must stay reserved for "not one of ours", because menus we did not
// build deliver dwItemData == 0.
func TestNodeDataIndexing(t *testing.T) {
	a := &appState{byID: map[uint32]*node{}}
	n1 := &node{label: "one"}
	n2 := &node{label: "two"}
	a.register(n1)
	a.register(n2)

	if n1.data == 0 || n2.data == 0 {
		t.Fatal("dwItemData must never be zero for our own items")
	}
	if a.nodeFromData(n1.data) != n1 || a.nodeFromData(n2.data) != n2 {
		t.Error("nodeFromData did not round trip")
	}
	if a.nodeFromData(0) != nil {
		t.Error("dwItemData 0 must resolve to nil")
	}
	if a.nodeFromData(uintptr(len(a.flat))+1) != nil {
		t.Error("out-of-range dwItemData must resolve to nil")
	}
}

// Command ids must be unique across the main menu, the tray menu and the error
// menu, since they all share one id space and one byID map.
func TestBuildNodesAssignsUniqueIDs(t *testing.T) {
	a := &appState{byID: map[uint32]*node{}, cfg: defaultConfig()}
	items := []Item{
		{Label: "A", Type: "item", Exec: "a.exe"},
		{Type: "separator"},
		{Label: "Sub", Type: "item", Items: []Item{
			{Label: "B", Type: "item", Exec: "b.exe"},
			{Label: "C", Type: "item", Exec: "c.exe"},
		}},
	}
	nodes := a.buildNodes(items)
	tray := a.trayNodes()

	if len(nodes) != 3 {
		t.Fatalf("got %d top-level nodes, want 3", len(nodes))
	}
	if !nodes[1].separator {
		t.Error("second node should be a separator")
	}
	if len(nodes[2].children) != 2 {
		t.Fatalf("submenu has %d children, want 2", len(nodes[2].children))
	}
	// A submenu parent is opened by the system, not by a command id.
	if nodes[2].id != 0 {
		t.Error("submenu parent should not consume a command id")
	}
	if nodes[1].id != 0 {
		t.Error("separator should not consume a command id")
	}

	seen := map[uint32]bool{}
	for id, n := range a.byID {
		if id == 0 {
			t.Error("id 0 must not be handed out: TPM_RETURNCMD uses it for \"nothing selected\"")
		}
		if seen[id] {
			t.Errorf("duplicate command id %d", id)
		}
		seen[id] = true
		if n == nil {
			t.Errorf("id %d maps to nil", id)
		}
	}
	// A, B and C from the config, plus every tray entry that is not a separator.
	want := 3 + (len(tray) - 2)
	if len(seen) != want {
		t.Errorf("registered %d ids, want %d", len(seen), want)
	}
}

// testWindow creates a host window of a class of its own on the test's thread
// and returns it with a function that takes the next message of one kind from
// its queue, if there is one.
func testWindow(t *testing.T) (a *appState, take func(msg uint32) bool) {
	t.Helper()
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	a = newTestApp()
	a.className = fmt.Sprintf("%s.test.%d.%s", classPrefix, os.Getpid(), t.Name())
	if !a.createHostWindow() {
		t.Skip("no window can be created here")
	}
	t.Cleanup(func() { destroyWindow(a.hwnd) })
	peekMessage := user32.NewProc("PeekMessageW")
	return a, func(msg uint32) bool {
		var m MSG
		const pmRemove = 1
		for {
			r, _, _ := peekMessage.Call(uintptr(unsafe.Pointer(&m)), uintptr(a.hwnd), uintptr(msg), uintptr(msg), pmRemove)
			if r == 0 || m.Message == msg {
				return r != 0
			}
			// WM_QUIT comes through every filter, and an earlier test that
			// destroyed its window on this thread has left one.
		}
	}
}

// A plain start hands over to the resident instance and has it show the menu. A
// start with --background, from the startup folder for example, only wants one
// to be there, and used to pop the menu open.
func TestSignalExistingServer(t *testing.T) {
	a, take := testWindow(t)
	mutex := `Local\` + a.className

	if !signalExistingServer(a.className, mutex, false) {
		t.Error("--background: the resident instance was not found")
	}
	if take(wmShowMenu) {
		t.Error("--background: the menu was opened")
	}
	if !signalExistingServer(a.className, mutex, true) {
		t.Error("the resident instance was not found")
	}
	if !take(wmShowMenu) {
		t.Error("the menu was not opened")
	}
	if signalExistingServer(a.className+".other", mutex+".other", true) {
		t.Error("found an instance for a config that has none")
	}
}

// One message repaints every arrow on screen, so a menu full of submenus asks
// once. Asking per item made that quadratic: a second for two hundred folders.
func TestArrowRepaintIsRequestedOnce(t *testing.T) {
	saved := app
	t.Cleanup(func() { app, borderHook = saved, 0 })
	a, take := testWindow(t)
	app = *a
	app.metrics, app.palette = computeMetrics(96, 16), darkPalette
	borderHook = 1 // as while a dark menu is open

	hdc, _, _ := gdi32.NewProc("CreateCompatibleDC").Call(0) // an off-screen pixel to draw on
	defer gdi32.NewProc("DeleteDC").Call(hdc)
	paint := func() {
		for range 200 {
			n := &node{label: "Folder", dyn: &dynSource{}}
			app.register(n)
			app.onDrawItem(&DRAWITEMSTRUCT{CtlType: odtMenu, ItemData: n.data, HDC: syscall.Handle(hdc), RcItem: RECT{0, 0, 100, 20}})
		}
	}
	for round := range 2 { // the second one shows that handling the message allows the next
		paint()
		n := 0
		for take(wmFixArrows) {
			n++
		}
		if n != 1 {
			t.Errorf("round %d: %d repaints requested, want 1", round+1, n)
		}
		wndProc(uintptr(app.hwnd), wmFixArrows, 0, 0)
	}
}

// What --config-check says about a target, in the menu and in the launchers.
func TestDescribeTarget(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone.exe")
	cases := []struct {
		exec, appID, special string
		confirms             bool
		target, note         string
	}{
		{special: "lock", target: "built-in: lock"},
		{special: "shutdown", confirms: true, target: "built-in: shutdown", note: "[confirms]"},
		{appID: "X!Y", target: "appId: X!Y"},
		{exec: "https://example.com/", target: "https://example.com/"},
		{exec: "::{20D04FE0-3AEA-1069-A2D8-08002B30309D}", target: "::{20D04FE0-3AEA-1069-A2D8-08002B30309D}"},
		{exec: "cmd", target: "cmd"},
		{exec: missing, target: missing, note: "[target not found]"},
	}
	for _, c := range cases {
		target, note := describeTarget(c.exec, c.appID, c.special, c.confirms)
		if target != c.target || strings.TrimSpace(note) != c.note {
			t.Errorf("%+v: got %q, %q", c, target, note)
		}
	}
}

func TestInstanceNames(t *testing.T) {
	classA, mutexA := instanceNames(`C:\App\config.json`)

	// Same file spelled differently (case, redundant path element) must map to
	// the same instance -- otherwise two servers would fight over one config.
	classB, mutexB := instanceNames(`c:\app\.\CONFIG.JSON`)
	if classA != classB || mutexA != mutexB {
		t.Errorf("same config gave different names:\n  %s / %s\n  %s / %s",
			classA, mutexA, classB, mutexB)
	}

	// A different config must get its own class and mutex so it starts its own
	// server instead of hijacking the first.
	classC, mutexC := instanceNames(`C:\App\other.json`)
	if classC == classA || mutexC == mutexA {
		t.Errorf("distinct configs collided: %s / %s", classC, mutexC)
	}

	// The names are used verbatim as a window class and a kernel object name.
	if classA == classPrefix || !strings.HasPrefix(classA, classPrefix+".") {
		t.Errorf("class name %q not suffixed from prefix", classA)
	}
	if !strings.HasPrefix(mutexA, mutexPrefix+".") {
		t.Errorf("mutex name %q not suffixed from prefix", mutexA)
	}
}
