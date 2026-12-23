//go:build windows

package main

import (
	"fmt"
	"io/fs"
	"slices"
	"testing"
	"time"
)

// fakeShares replaces the question to Windows, so that no test touches the
// network. The share does not answer until answer is called.
func fakeShares(t *testing.T) (asked func() int, answer func(error)) {
	t.Helper()
	savedAsk, savedShares := askShare, shares
	questions := make(chan string, 100)
	answers := make(chan error)
	askShare = func(root string) error {
		questions <- root
		return <-answers
	}
	shares = map[string]*shareState{}
	t.Cleanup(func() {
		close(answers) // lets go of whoever is still waiting
		sharesMu.Lock()
		defer sharesMu.Unlock()
		askShare, shares = savedAsk, savedShares
	})
	return func() int { return len(questions) }, func(err error) { answers <- err }
}

// age makes what is known about every share old enough to be asked again.
func age() {
	sharesMu.Lock()
	defer sharesMu.Unlock()
	for _, s := range shares {
		s.at = s.at.Add(-2 * shareTTL)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("%s: did not happen", what)
}

func TestShareRoot(t *testing.T) {
	cases := map[string]string{
		`\\Server\Share`:            `\\server\share\`,
		`\\server\share\dir\a.exe`:  `\\server\share\`,
		`//server/share/dir`:        `\\server\share\`,
		`C:\Windows\notepad.exe`:    "",
		`notepad.exe`:               "",
		`\\?\C:\Windows`:            "",
		`shell:AppsFolder\Foo!App`:  "",
		`::{20D04FE0-3AEA-1069-A2}`: "",
		``:                          "",
	}
	for path, want := range cases {
		if got := shareRoot(path); got != want {
			t.Errorf("shareRoot(%q) = %q, want %q", path, got, want)
		}
	}
}

// The wait is paid once. From then on the share is asked in the background, and
// used again as soon as it is back.
func TestShareReachableWaitsOnlyOnce(t *testing.T) {
	asked, answer := fakeShares(t)
	const path = `\\server\share\tool.exe`

	start := time.Now()
	if shareReachable(path) {
		t.Fatal("a share that does not answer counts as reachable")
	}
	if d := time.Since(start); d < shareTimeout || d > 10*shareTimeout {
		t.Errorf("the first wait took %v, want about %v", d, shareTimeout)
	}

	start = time.Now()
	for range 100 {
		shareReachable(`\\SERVER\Share\another.exe`)
	}
	age()
	shareReachable(path)
	if d := time.Since(start); d > shareTimeout/2 {
		t.Errorf("the calls after that waited again, %v in all", d)
	}
	if n := asked(); n != 1 {
		t.Errorf("asked %d times, want once while there is no answer", n)
	}

	answer(nil)
	eventually(t, "the answer counts", func() bool { return shareReachable(path) })
}

// A share whose root may not be read is there; one that Windows cannot find is
// not.
func TestShareAnswers(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{nil, true},
		{&fs.PathError{Op: "stat", Err: fs.ErrPermission}, true},
		{&fs.PathError{Op: "stat", Err: fs.ErrNotExist}, false},
	} {
		t.Run(fmt.Sprint(c.err), func(t *testing.T) {
			_, answer := fakeShares(t)
			go answer(c.err)
			if got := shareReachable(`\\server\share`); got != c.want {
				t.Errorf("reachable = %v, want %v", got, c.want)
			}
		})
	}
}

// The regression: one folder entry on a share that was not there kept the whole
// menu off the screen for three quarters of a minute.
func TestUnreachableShareDoesNotHoldUpTheMenu(t *testing.T) {
	_, answer := fakeShares(t)
	defer purgeCaches()
	purgeCaches()
	a := newTestApp()
	a.metrics = computeMetrics(96, 16)
	items := []Item{
		{Label: "Folder", Folder: `\\server\share\projects`},
		{Label: "Program", Exec: `\\server\share\tool.exe`},
		{Label: "Text", Exec: `\\server\share\notes.txt`},
		{Label: "Icon", Exec: `C:\Windows\System32\notepad.exe`, Icon: `\\server\share\icon.ico`},
	}

	iconsMissing = false
	start := time.Now()
	nodes := a.buildNodes(items)
	a.resolveIcons(nodes)
	opened := labels(a.expand(nodes[0].dyn))
	if d := time.Since(start); d > 10*shareTimeout { // generous for a slow machine, and far from 42 seconds
		t.Errorf("building the menu and opening the folder took %v", d)
	}
	for _, n := range nodes {
		if n.icon == 0 {
			t.Errorf("%s: no icon at all", n.label)
		}
	}
	if want := []string{"Open Folder", "----", "More…"}; !slices.Equal(opened, want) {
		t.Errorf("the folder shows %q, want %q", opened, want)
	}
	if !iconsMissing {
		t.Error("the menu does not know that its icons are stand-ins, so they would stay")
	}
	if len(iconSourceCache) != 1 { // the explicit icon, which says where it is
		t.Errorf("stand-ins were cached: %v", iconSourceCache)
	}

	// Once the share is back, there is nothing left to stand in for.
	answer(fs.ErrPermission)
	eventually(t, "the share is back", func() bool { return shareReachable(`\\server\share`) })
}
