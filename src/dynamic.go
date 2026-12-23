//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// A dynamic submenu is one whose children are discovered when it is opened
// rather than read from the config. The whole point is that the cost is
// proportional to what the user actually opens: {"folder": "C:\\", "depth": 3}
// is a legal entry, and expanding it up front would turn every taskbar click
// into a multi-second stat storm.

type dynKind int

const (
	dynFolder   dynKind = iota // one or more directory roots, merged
	dynShell                   // a shell namespace folder, by parsing name
	dynSettings                // the curated ms-settings list
)

// dynSource describes what a dynamic submenu enumerates.
//
// Several roots rather than one because the Start Menu is genuinely two
// directories that Explorer presents as a single tree, and merging them turns
// out to be the same code as walking one folder with a one-element list.
type dynSource struct {
	kind  dynKind
	roots []string
	depth int
	limit int
	sort  string

	// drivesOnly filters a shell listing down to drive roots; This PC also
	// contains the Documents/Pictures/... shortcuts, which are their own
	// catalog entries.
	drivesOnly bool

	// openLabel, when set, puts an "Open X" item and a separator at the top --
	// the classic "display as menu" behaviour, and the answer to "I wanted to
	// open Downloads, not browse it".
	openLabel string
}

// Defaults and clamps for the config keys. depth is capped on purpose: the
// point of nesting is convenience, and past twenty levels a menu is worse
// than Explorer at every job it might be doing.
const (
	defaultDepth = 5
	maxDepth     = 20
	defaultLimit = 200
	maxLimit     = 2000
)

// walkBudget bounds what a single population spends on asking the shell, which
// is what costs time per entry: enumerating one of its folders, and looking up
// the localized names in a directory.
//
// The deadline only takes effect between entries, so it cannot interrupt a
// single blocking directory read. That case is covered by shareReachable for a
// share that is not there, and by readDirTimeout for a disk that is slow.
type walkBudget struct {
	nodes    int
	deadline time.Time
}

const (
	budgetNodes   = 2000
	budgetTimeout = 500 * time.Millisecond
)

func newBudget() *walkBudget {
	return &walkBudget{nodes: budgetNodes, deadline: time.Now().Add(budgetTimeout)}
}

func (b *walkBudget) spent() bool {
	return b.nodes <= 0 || time.Now().After(b.deadline)
}

func (b *walkBudget) take(n int) { b.nodes -= n }

// dynSourceFor returns the description of a dynamic submenu for an item, or nil
// when the item is not one. Both routes end up here: an explicit folder, and a
// catalog special that stands for one or more well-known directories.
func dynSourceFor(it Item) *dynSource {
	if it.Folder != "" {
		return &dynSource{
			kind:      dynFolder,
			roots:     []string{it.Folder},
			depth:     clampDepth(it.Depth),
			limit:     clampLimit(it.Limit),
			sort:      it.Sort,
			openLabel: it.Label,
		}
	}
	if it.Special == "" {
		return nil
	}
	e, ok := lookupSpecial(it.Special)
	if !ok || e.kind != kindDyn {
		return nil
	}
	roots := make([]string, 0, len(e.roots))
	for _, r := range e.roots {
		if r = resolveRoot(r); r != "" {
			roots = append(roots, r)
		}
	}
	d := &dynSource{
		kind:       e.dynKind,
		roots:      roots,
		depth:      clampDepth(it.Depth),
		limit:      clampLimit(it.Limit),
		sort:       it.Sort,
		drivesOnly: e.drivesOnly,
	}
	// Only a directory listing gets an "Open …" lead item; there is nothing
	// sensible to open for the settings list, and This PC already appears as a
	// Place of its own.
	if d.kind == dynFolder {
		d.openLabel = it.Label
	}
	return d
}

// knownFolderPrefix marks a catalog root that names a Windows known folder
// rather than a path; see resolveRoot.
const knownFolderPrefix = "known:"

// knownFolder pairs a known folder's id with the path it has when nothing has
// redirected it -- used only if the API itself fails.
type knownFolder struct {
	id       GUID
	fallback string
}

// knownFolders are the FOLDERID_* values the catalog refers to.
var knownFolders = map[string]knownFolder{
	// FOLDERID_Desktop {B4BFCC3A-DB2C-424C-B029-7FE99A87C641}
	"Desktop": {GUID{0xB4BFCC3A, 0xDB2C, 0x424C, [8]byte{0xB0, 0x29, 0x7F, 0xE9, 0x9A, 0x87, 0xC6, 0x41}},
		`%USERPROFILE%\Desktop`},
	// FOLDERID_PublicDesktop {C4AA340D-F20F-4863-AFEF-F87EF2E6BA25}
	"PublicDesktop": {GUID{0xC4AA340D, 0xF20F, 0x4863, [8]byte{0xAF, 0xEF, 0xF8, 0x7E, 0xF2, 0xE6, 0xBA, 0x25}},
		`%PUBLIC%\Desktop`},
	// FOLDERID_Documents {FDD39AD0-238F-46AF-ADB4-6C85480369C7}
	"Documents": {GUID{0xFDD39AD0, 0x238F, 0x46AF, [8]byte{0xAD, 0xB4, 0x6C, 0x85, 0x48, 0x03, 0x69, 0xC7}},
		`%USERPROFILE%\Documents`},
	// FOLDERID_Downloads {374DE290-123F-4565-9164-39C4925E467B}
	"Downloads": {GUID{0x374DE290, 0x123F, 0x4565, [8]byte{0x91, 0x64, 0x39, 0xC4, 0x92, 0x5E, 0x46, 0x7B}},
		`%USERPROFILE%\Downloads`},
	// FOLDERID_Pictures {33E28130-4E1E-4676-835A-98395C3BC3BB}
	"Pictures": {GUID{0x33E28130, 0x4E1E, 0x4676, [8]byte{0x83, 0x5A, 0x98, 0x39, 0x5C, 0x3B, 0xC3, 0xBB}},
		`%USERPROFILE%\Pictures`},
}

// resolveRoot turns one catalog root into a path: "known:<name>" through
// SHGetKnownFolderPath, anything else through %VAR% expansion.
func resolveRoot(r string) string {
	name, ok := strings.CutPrefix(r, knownFolderPrefix)
	if !ok {
		return expandEnv(r)
	}
	kf, ok := knownFolders[name]
	if !ok {
		return ""
	}
	if p := knownFolderPath(&kf.id); p != "" {
		return p
	}
	return expandEnv(kf.fallback)
}

// dynSummary describes where a dynamic submenu's contents will come from, for
// --config-check. It lives here rather than in printItems so that adding a
// dynKind is a change to one file.
func dynSummary(d *dynSource) string {
	switch d.kind {
	case dynSettings:
		return fmt.Sprintf("%d settings pages", len(settingsPages))
	case dynShell:
		// A shell moniker is not a path; stat'ing it would report every one of
		// them as missing.
		return strings.Join(d.roots, " + ")
	default:
		roots := make([]string, 0, len(d.roots))
		for _, r := range d.roots {
			if _, err := os.Stat(r); err != nil {
				r += " [missing]"
			}
			roots = append(roots, r)
		}
		return fmt.Sprintf("depth %d, limit %d: %s", d.depth, d.limit, strings.Join(roots, " + "))
	}
}

// expand produces a dynamic submenu's children.
//
// Deliberately produces nodes and never touches an HMENU: that keeps the
// enumeration testable on its own and independent of how it happens to be
// triggered.
func (a *appState) expand(d *dynSource) []*node {
	b := newBudget()

	switch d.kind {
	case dynShell:
		return a.nonEmpty(a.expandShell(d, b))
	case dynSettings:
		return a.nonEmpty(a.expandSettings())
	}

	entries := a.nonEmpty(a.expandFolder(d.roots, d.depth, d.limit, d.sort, b))
	if d.openLabel == "" || len(d.roots) == 0 {
		return entries
	}
	open := a.leafNode(fmt.Sprintf(ui.OpenFolderFormat, d.openLabel), d.roots[0])
	sep := &node{separator: true, disabled: true}
	a.register(sep)
	return append([]*node{open, sep}, entries...)
}

// nonEmpty replaces nothing at all with a visible "(empty)", since a popup of
// two spacers renders as a puzzling sliver.
func (a *appState) nonEmpty(out []*node) []*node {
	if len(out) == 0 {
		return []*node{a.disabledNode(ui.EmptyFolder)}
	}
	return out
}

// expandShell lists a shell namespace folder. Unlike a directory these are
// sorted by the shell already, but not always the way a menu wants, so the
// display names are re-sorted here for the same reason folders are. Drives go by
// their letter, as in Explorer: their display names start with the volume label.
func (a *appState) expandShell(d *dynSource, b *walkBudget) []*node {
	if len(d.roots) == 0 {
		return nil
	}
	entries, complete := shellListing(d.roots[0], b)

	kept := make([]shellEntry, 0, len(entries))
	for _, e := range entries {
		if d.drivesOnly && !isDriveRoot(e.parsing) {
			continue
		}
		kept = append(kept, e)
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if d.drivesOnly {
			return compareNames(kept[i].parsing, kept[j].parsing) < 0
		}
		return compareNames(kept[i].display, kept[j].display) < 0
	})

	// A listing the deadline cut short is as incomplete as one the limit cut,
	// and gets the same way out to the full folder.
	truncated := !complete
	if len(kept) > d.limit {
		kept = kept[:d.limit]
		truncated = true
	}

	out := make([]*node, 0, len(kept)+1)
	for _, e := range kept {
		// leafNode's deferred resolveIconSource handles both shapes a shell
		// child can take: a moniker goes to the image factory (a Store app's
		// package logo), and a drive root like C:\ resolves to the real drive
		// icon rather than the generic fallback a hardcoded source would give.
		out = append(out, a.leafNode(e.display, launchTargetFor(e.parsing)))
	}
	if truncated {
		out = append(out, a.moreNode(d.roots))
	}
	return out
}

// expandSettings turns the curated ms-settings list into a two-level tree.
func (a *appState) expandSettings() []*node {
	// Every page shares one icon, so it is resolved once rather than once per
	// page -- expandEnv is a GetEnvironmentVariableW syscall, and this runs
	// inside WM_INITMENUPOPUP.
	iconFile, iconIdx := resolveIconSource("", expandEnv(settingsIcon))

	var out []*node
	group := ""
	var current *node
	for _, s := range settingsPages {
		if s.group != group {
			group = s.group
			current = &node{label: settingsGroupLabel(s.group)}
			current.iconFile, current.iconIdx = iconFile, iconIdx
			a.register(current)
			out = append(out, current)
		}
		n := a.registerCommand(&node{label: settingsPageLabel(s), exec: s.uri, show: showNormal})
		n.iconFile, n.iconIdx = iconFile, iconIdx
		current.children = append(current.children, n)
	}
	return out
}

// expandFolder lists one level of one or more merged roots.
func (a *appState) expandFolder(roots []string, depth, limit int, sortMode string, b *walkBudget) []*node {
	if depth <= 0 || b.spent() {
		return nil
	}

	lists := make([][]dirEntry, 0, len(roots))
	timedOut := false
	for _, root := range roots {
		// A missing root is normal rather than exceptional: the per-user Start
		// Menu tree does not exist on a fresh profile, and %PUBLIC%\Desktop may
		// be absent. Only every root failing produces an empty menu.
		if !shareReachable(root) {
			timedOut = true
			continue
		}
		ents, err := readDirWithin(root, readDirTimeout)
		if err == errReadDirTimeout {
			timedOut = true
			logf("folder %s: listing took longer than %v, skipped", root, readDirTimeout)
			continue
		}
		if err != nil {
			continue
		}
		lists = append(lists, collectEntries(root, ents, b))
	}

	merged := mergeLevels(lists)
	sortDirEntries(merged, sortMode)

	truncated := false
	if len(merged) > limit {
		merged = merged[:limit]
		truncated = true
	}
	b.take(len(merged))

	out := make([]*node, 0, len(merged)+1)
	for _, e := range merged {
		if e.dir && depth > 1 {
			n := &node{label: e.label}
			n.dyn = &dynSource{kind: dynFolder, roots: e.roots, depth: depth - 1, limit: limit, sort: sortMode}
			n.iconFile, n.iconLazy = e.path, true
			a.register(n)
			out = append(out, n)
			continue
		}
		out = append(out, a.leafNode(e.label, e.path))
	}

	// Only when something is actually missing. A level is listed in one go and
	// the levels below are populated lazily with budgets of their own, so a
	// budget that ran out while this level was listed cut nothing off; a root
	// that did not answer did. Either way the overflow entry opens the folder in
	// Explorer, which waits as long as the share needs.
	if truncated || timedOut {
		out = append(out, a.moreNode(roots))
	}
	return out
}

// readDirTimeout bounds one directory listing. os.ReadDir cannot be cancelled,
// and on a share that is lost midway it blocks until the SMB client gives up --
// tens of seconds with the menu frozen on screen, since this runs inside
// WM_INITMENUPOPUP. Generous on purpose: a local disk spinning up must still
// make it.
const readDirTimeout = 2 * time.Second

var errReadDirTimeout = fmt.Errorf("directory listing timed out")

// readDirWithin is os.ReadDir with a timeout. The listing runs on its own
// goroutine, which is safe because it is plain file I/O with no Win32 UI or COM
// involved; everything done with the result stays on the UI thread. On a
// timeout the goroutine is abandoned and finishes on its own -- the channel is
// buffered so it never blocks.
func readDirWithin(root string, timeout time.Duration) ([]os.DirEntry, error) {
	type result struct {
		ents []os.DirEntry
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		ents, err := os.ReadDir(root)
		ch <- result{ents, err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.ents, r.err
	case <-timer.C:
		return nil, errReadDirTimeout
	}
}

// leafNode is one enumerated entry. iconFile holds the raw path, not a resolved
// source: both the resolution and the extraction wait for the first paint, so a
// level of two hundred entries costs neither on the way in. See onDrawItem.
func (a *appState) leafNode(label, path string) *node {
	n := a.registerCommand(&node{label: label, exec: path, show: showNormal})
	n.iconFile, n.iconLazy = path, true
	return n
}

func (a *appState) disabledNode(label string) *node {
	n := &node{label: label, disabled: true}
	a.register(n)
	return n
}

// moreNode is the overflow entry. It is enabled and opens the containing folder,
// so hitting the limit is a door rather than a dead end.
func (a *appState) moreNode(roots []string) *node {
	if len(roots) > 0 {
		return a.leafNode(ui.More, roots[0])
	}
	return a.disabledNode(ui.More)
}

// hiddenOrSystem keeps the entries Explorer hides out of the menu. Without it
// the Start Menu tree shows desktop.ini siblings and a user's profile folder
// shows AppData, NTUSER.DAT and a dozen other things nobody put there to click.
func hiddenOrSystem(info os.FileInfo) bool {
	d, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return false
	}
	const fileAttributeHidden, fileAttributeSystem = 0x2, 0x4
	return d.FileAttributes&(fileAttributeHidden|fileAttributeSystem) != 0
}

// ---------------------------------------------------------------------------
// Shell listing cache
// ---------------------------------------------------------------------------

// Enumerating the AppsFolder takes 100-300ms, and WM_INITMENUPOPUP runs inside
// the menu's modal loop, so the flyout visibly stalls for that long. The set of
// installed applications changes on install and uninstall, not between two
// clicks, so the listing is cached for the process lifetime with a short TTL.
//
// Only the strings are cached, never the icons: those are DPI-dependent and
// belong to iconFor's own cache.
type shellListingEntry struct {
	entries []shellEntry
	at      time.Time
}

var shellListings = map[string]shellListingEntry{}

const shellListingTTL = 5 * time.Minute

// shellListing always enumerates up to maxLimit rather than the entry's own
// limit: the cache is shared by every entry naming the same folder, so it must
// hold the fullest listing any of them could ask for. Trimming happens per entry
// in expandShell.
//
// complete is false when the walk budget cut the enumeration short. Such a
// listing is shown but not cached: caching it would hide the missing entries
// for the whole TTL, with nothing on screen saying anything was missing.
func shellListing(parsingName string, b *walkBudget) (entries []shellEntry, complete bool) {
	if c, ok := shellListings[parsingName]; ok && time.Since(c.at) < shellListingTTL {
		return c.entries, true
	}
	entries, complete = enumShellFolder(parsingName, maxLimit, b)
	if len(entries) == 0 || !complete {
		return entries, complete // do not cache a failure or a partial list; the next open retries
	}
	shellListings[parsingName] = shellListingEntry{entries: entries, at: time.Now()}
	return entries, true
}

// purgeShellListings drops the cache on config reload, so "Reload config" is
// also the answer to "I just installed something and it is not in the list".
func purgeShellListings() { clear(shellListings) }

// ---------------------------------------------------------------------------
// Directory listing -- pure logic, no Win32
// ---------------------------------------------------------------------------

type dirEntry struct {
	label string
	path  string
	dir   bool
	// roots carries every directory this entry was merged from, so the level
	// below can merge in turn.
	roots []string

	// size, created and modified back the sizeAsc/sizeDesc, createdAsc/createdDesc
	// and modifiedAsc/modifiedDesc sort modes. size is meaningless for a
	// directory (its total is never computed -- that would mean recursively
	// stat-ing the whole subtree, exactly what the budgeted, one-level-at-a-time
	// design avoids) and is left zero there; sortDirEntries never reads it for a
	// directory entry.
	size     int64
	created  time.Time
	modified time.Time
}

// collectEntries turns one ReadDir result into level entries, dropping what a
// menu should never show.
//
// The names Explorer shows come from the shell, at up to half a millisecond
// each, so it is asked only where there is something to learn, and only while
// the budget lasts. An entry after that goes by its name on disk.
func collectEntries(root string, ents []os.DirEntry, b *walkBudget) []dirEntry {
	// desktop.ini is the only thing that can rename a file, so the level can
	// decide once whether any of its files need the lookup at all. See
	// localizedName.
	renames := renamesFiles(root, ents)

	out := make([]dirEntry, 0, len(ents))
	for _, e := range ents {
		name := e.Name()
		if skipEntry(name) {
			continue
		}
		// A symlink or reparse point is how a directory walk becomes infinite;
		// junctions under a user profile point back up the tree routinely.
		if e.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if hiddenOrSystem(info) {
			continue
		}
		full := filepath.Join(root, name)
		d := dirEntry{label: displayName(name, e.IsDir()), path: full, dir: e.IsDir(), modified: info.ModTime()}
		if !d.dir {
			d.size = info.Size()
		}
		// The desktop.ini that renames a folder is the one inside it, which this
		// level cannot see. But Windows only looks for one in a folder that is
		// marked read-only, so the mark tells which folders to ask about. (The
		// system attribute counts as well, but hides the folder from the menu.)
		customized := false
		if wd, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
			d.created = time.Unix(0, wd.CreationTime.Nanoseconds())
			customized = d.dir && wd.FileAttributes&syscall.FILE_ATTRIBUTE_READONLY != 0
		}
		if (renames || customized) && !b.spent() {
			if l := localizedName(full); l != "" {
				d.label = l
			}
		}
		if d.dir {
			d.roots = []string{full}
		}
		out = append(out, d)
	}
	return out
}

// desktopIni is both the file a listing hides and the file that decides whether
// anything in that listing is renamed.
const desktopIni = "desktop.ini"

// renamesFiles reports whether a folder's desktop.ini gives files in it another
// name. Few do: most only set the icon or the name of the folder itself, like
// the ones in Downloads and Documents, which can hold thousands of files.
func renamesFiles(root string, ents []os.DirEntry) bool {
	i := slices.IndexFunc(ents, func(e os.DirEntry) bool { return skipEntry(e.Name()) })
	if i < 0 {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(root, ents[i].Name()))
	return err != nil || strings.Contains(strings.ToLower(string(decodeText(raw))), "[localizedfilenames]")
}

func skipEntry(name string) bool {
	return strings.EqualFold(name, desktopIni)
}

// displayName is what the entry is called in the menu: the file name with a
// shortcut extension removed, because "Firefox.lnk" is not what anyone calls it.
// Every other extension is left alone -- hiding ".txt" would make two different
// files look identical.
func displayName(name string, isDir bool) string {
	if isDir {
		return name
	}
	ext := strings.ToLower(filepath.Ext(name))
	if ext == ".lnk" || ext == ".url" {
		return name[:len(name)-len(ext)]
	}
	return name
}

// mergeLevels folds the listings of several roots into one.
//
// Directories with the same display name become a single entry carrying every
// matching path, which is what makes the two Start Menu trees read as the one
// menu Explorer shows rather than two half-menus; recursion then re-merges each
// level below. Files with the same name de-duplicate, with the first list
// winning -- callers pass the per-user root first, since that is the copy the
// user can actually edit.
//
// Comparison is case-insensitive because Windows paths are.
//
// File de-duplication is strictly across roots. Two files of one folder can
// share a display name -- "Foo.lnk" and "Foo.url" both read "Foo" -- and those
// are two different things, so both stay.
func mergeLevels(lists [][]dirEntry) []dirEntry {
	var out []dirEntry
	type seen struct{ at, list int }
	index := map[string]seen{}

	for li, list := range lists {
		for _, e := range list {
			key := strings.ToLower(e.label) + "\x00"
			if e.dir {
				key += "d"
			} else {
				key += "f"
			}
			if s, ok := index[key]; ok {
				if e.dir {
					out[s.at].roots = append(out[s.at].roots, e.roots...)
					continue
				}
				if s.list != li {
					continue // a duplicate from a later root: the first one seen wins
				}
				// Same folder, same display name: a different file. Kept, and
				// the index still points at the first for later roots to match.
			} else {
				index[key] = seen{at: len(out), list: li}
			}
			out = append(out, e)
		}
	}
	return dropShadowedFiles(out)
}

// dropShadowedFiles removes a file whose display name matches a directory's at
// the same level.
//
// This is not hypothetical tidying: the per-user Start Menu ships both an
// "Administrative Tools" folder and an "Administrative Tools.lnk" pointing at
// it, so the merged level would otherwise show the same words twice, one of
// them with a flyout and one without. Keeping the directory keeps the entry
// that can actually be browsed.
func dropShadowedFiles(in []dirEntry) []dirEntry {
	dirs := make(map[string]bool, len(in))
	for _, e := range in {
		if e.dir {
			dirs[strings.ToLower(e.label)] = true
		}
	}
	out := in[:0]
	for _, e := range in {
		if !e.dir && dirs[strings.ToLower(e.label)] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// Sort mode values for the "sort" config key on a folder submenu. Plain
// strings, not a Go enum, because that is what the JSON field holds and what
// normItems validates against; see config.go.
const (
	sortNameAsc      = "nameAsc"
	sortNameDesc     = "nameDesc"
	sortTypeAsc      = "typeAsc"
	sortTypeDesc     = "typeDesc"
	sortSizeAsc      = "sizeAsc"
	sortSizeDesc     = "sizeDesc"
	sortCreatedAsc   = "createdAsc"
	sortCreatedDesc  = "createdDesc"
	sortModifiedAsc  = "modifiedAsc"
	sortModifiedDesc = "modifiedDesc"
)

// sortDirEntries orders a level: directories always come before files,
// regardless of mode -- a submenu that mixed them would defeat the point of
// browsing a folder as a menu. Within each group, mode picks the ordering; a
// tie (including plain nameAsc, and any unrecognised mode) falls back to the
// label as Explorer orders names (see compareNames), then the raw path, for a
// fully stable order.
//
// It is what Explorer does and what the classic cascading Start menu did, so
// nameAsc is what the muscle memory expects. Sorting on the label rather than
// the file name is the part that matters in a Start Menu: it files
// "Firefox.lnk" under F where someone looking for Firefox will look.
func sortDirEntries(e []dirEntry, mode string) {
	sort.SliceStable(e, func(i, j int) bool {
		if e[i].dir != e[j].dir {
			return e[i].dir
		}
		if less, ok := sortLess(e[i], e[j], mode); ok {
			return less
		}
		return labelLess(e[i], e[j])
	})
}

// sortLess applies mode's primary key to two entries already known to be in
// the same group (both directories or both files). It reports ok=false --
// meaning "fall back to label order" -- on a tie, and also for typeAsc/
// typeDesc and sizeAsc/sizeDesc when the pair is a pair of directories: a
// directory has no extension, and its total size is never computed (that
// would mean recursively stat-ing the whole subtree, exactly what the
// budgeted, one-level-at-a-time walk exists to avoid). createdAsc/createdDesc
// and modifiedAsc/modifiedDesc have no such exception: a directory's own
// timestamp is as real as a file's, so it takes part in date ordering too.
func sortLess(a, b dirEntry, mode string) (less, ok bool) {
	switch mode {
	case sortNameDesc:
		if c := compareNames(a.label, b.label); c != 0 {
			return c > 0, true
		}
	case sortTypeAsc, sortTypeDesc:
		if a.dir {
			break
		}
		if ea, eb := strings.ToLower(filepath.Ext(a.path)), strings.ToLower(filepath.Ext(b.path)); ea != eb {
			if mode == sortTypeDesc {
				return ea > eb, true
			}
			return ea < eb, true
		}
	case sortSizeAsc, sortSizeDesc:
		if a.dir {
			break
		}
		if a.size != b.size {
			if mode == sortSizeDesc {
				return a.size > b.size, true
			}
			return a.size < b.size, true
		}
	case sortCreatedAsc, sortCreatedDesc:
		if !a.created.Equal(b.created) {
			if mode == sortCreatedDesc {
				return a.created.After(b.created), true
			}
			return a.created.Before(b.created), true
		}
	case sortModifiedAsc, sortModifiedDesc:
		if !a.modified.Equal(b.modified) {
			if mode == sortModifiedDesc {
				return a.modified.After(b.modified), true
			}
			return a.modified.Before(b.modified), true
		}
	}
	return false, false
}

// labelLess is the tiebreak every mode falls back to.
func labelLess(a, b dirEntry) bool {
	if c := compareNames(a.label, b.label); c != 0 {
		return c < 0
	}
	return strings.ToLower(a.path) < strings.ToLower(b.path)
}

// clampDepth and clampLimit keep a hand-edited config inside the range the
// budget was sized for.
func clampDepth(d int) int {
	switch {
	case d <= 0:
		return defaultDepth
	case d > maxDepth:
		return maxDepth
	default:
		return d
	}
}

func clampLimit(l int) int {
	switch {
	case l <= 0:
		return defaultLimit
	case l > maxLimit:
		return maxLimit
	default:
		return l
	}
}
