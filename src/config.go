package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// Config is the on-disk config.json.
type Config struct {
	TrayIcon  *bool      `json:"trayIcon"`
	IconSize  int32      `json:"iconSize"`
	Theme     string     `json:"theme"`    // auto | dark | light
	Anchor    string     `json:"anchor"`   // taskbar | cursor
	Language  string     `json:"language"` // auto | a language tag such as "de"
	Items     []Item     `json:"items"`
	Launchers []Launcher `json:"launchers"`

	// HasDynamic is set during normalisation when any entry enumerates itself
	// when opened. It is what lets a config without such entries keep the
	// build-once-and-cache fast path untouched.
	HasDynamic bool `json:"-"`

	// Warnings collected while loading: unknown keys and types, bad enum values,
	// items that carry neither exec nor children. Surfaced in the tray tooltip
	// rather than blocking the menu.
	Warnings []string `json:"-"`
}

// Launcher is a standalone, pin-to-taskbar entry. It is deliberately separate
// from the menu Items: a launcher is a flat target (no submenus or separators)
// that TaskbarMenu can run directly (--launch <id>) or turn into a pinnable
// shortcut (--make-launcher). The id is the stable key both the command line and
// the generated shortcut's AppUserModelID are built from, so it must not change
// once a launcher has been pinned.
type Launcher struct {
	Id       string   `json:"id"`
	Label    string   `json:"label"`
	Exec     string   `json:"exec"`
	AppID    string   `json:"appId"`   // AppUserModelID of a Microsoft Store app
	Special  string   `json:"special"` // catalog id; see special.go
	Args     []string `json:"args"`
	Icon     string   `json:"icon"`
	Cwd      string   `json:"cwd"`
	Elevated bool     `json:"elevated"`
	Show     string   `json:"show"`    // normal | minimized | maximized | hidden
	Confirm  *bool    `json:"confirm"` // power actions only; see Item.Confirm

	// index is the entry's place in the file. Warnings name it, and an entry
	// skipped before this one must not shift it.
	index int
}

// Item is one menu entry. An entry with Items is a submenu and ignores Exec.
type Item struct {
	Label    string   `json:"label"`
	Type     string   `json:"type"` // item | separator
	Exec     string   `json:"exec"`
	AppID    string   `json:"appId"`   // AppUserModelID of a Microsoft Store app
	Special  string   `json:"special"` // catalog id; see special.go
	Folder   string   `json:"folder"`  // directory enumerated live into a submenu
	Depth    int      `json:"depth"`   // folder recursion, 1..20
	Limit    int      `json:"limit"`   // max entries per level
	Sort     string   `json:"sort"`    // nameAsc | nameDesc | typeAsc | typeDesc | sizeAsc | sizeDesc | createdAsc | createdDesc | modifiedAsc | modifiedDesc
	Args     []string `json:"args"`
	Icon     string   `json:"icon"`
	Cwd      string   `json:"cwd"`
	Elevated bool     `json:"elevated"`
	Show     string   `json:"show"` // normal | minimized | maximized | hidden
	Tooltip  string   `json:"tooltip"`
	Items    []Item   `json:"items"`

	// OpenAll adds a one-click "Open all" entry above this submenu's own
	// entries, with a separator below, that launches every one of them. Only
	// meaningful alongside Items -- see normItems and buildNodes.
	OpenAll bool `json:"openAll"`

	// Confirm gates a power action behind a yes/no dialog. A *bool for the same
	// reason TrayIcon is one: the default is true for the destructive actions
	// and false for the reversible ones, so "not set" has to be distinguishable
	// from an explicit false.
	Confirm *bool `json:"confirm"`
}

// Show state constants, mirroring the SW_* values so they can be handed
// straight to ShellExecuteEx.
const (
	showNormal    = 1
	showMinimized = 2
	showMaximized = 3
	showHidden    = 0
)

// stamp is the cheap change detector used for hot reload. Comparing mtime and
// size on every show costs ~50us, needs no watcher goroutine, and cannot miss
// an edit the way a debounced notification can.
type stamp struct {
	mod  time.Time
	size int64
	ok   bool
}

func statStamp(path string) stamp {
	fi, err := os.Stat(path)
	if err != nil {
		return stamp{}
	}
	return stamp{mod: fi.ModTime(), size: fi.Size(), ok: true}
}

func (s stamp) equal(o stamp) bool {
	return s.ok == o.ok && s.size == o.size && s.mod.Equal(o.mod)
}

// The icon edge length in logical pixels.
const (
	defaultIconSize = 16
	maxIconSize     = 64
)

func defaultConfig() *Config {
	t := true
	return &Config{
		TrayIcon: &t,
		IconSize: defaultIconSize,
		Theme:    "auto",
		Anchor:   "taskbar",
		Language: "auto",
	}
}

// LoadConfig reads and normalises config.json. A parse error is returned to the
// caller, which shows it in the menu rather than failing silently -- with hot
// reload that makes fixing the file self-correcting.
//
// It does not touch the active language: a special without a label of its own
// is named from whatever ui holds at the time. Callers that show those labels
// go through loadConfigLocalized (lang.go), which resolves the config's own
// language first.
func LoadConfig(path string) (*Config, error) {
	cfg, err := decodeConfig(path)
	if err != nil {
		return nil, err
	}
	cfg.normalize()
	return cfg, nil
}

// decodeConfig is the parsing half of LoadConfig, without normalisation. Split
// out because normalisation reads the active language (catalog labels), and
// which language is active is itself decided by a key in this file.
func decodeConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	raw = decodeText(raw)

	cfg := defaultConfig()
	// Not a json.Decoder, which stops after the first value: with one closing
	// brace too many, everything below it would be ignored without a word.
	if err := json.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", jsonErrorPosition(raw, err), err)
	}
	cfg.warnUnknownKeys(raw)
	return cfg, nil
}

// decodeText turns whatever a Windows text editor produced into plain UTF-8.
//
// This is not hypothetical tidiness. Some editors start a file with a BOM, and
// encoding/json rejects one with "invalid character 'ï' looking for beginning
// of value" -- a message that gives no hint that the file is fine and the
// encoding is not. Others, Windows PowerShell's Set-Content among them, write
// the ANSI code page, which is recognized by not being valid UTF-8. Read as
// UTF-8 anyway, every umlaut would become U+FFFD, and --config-format would
// write that back to the file.
func decodeText(raw []byte) []byte {
	switch {
	case len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF:
		return raw[3:]
	case len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE:
		return utf16ToUTF8(raw[2:], binary.LittleEndian)
	case len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF:
		return utf16ToUTF8(raw[2:], binary.BigEndian)
	case !utf8.Valid(raw):
		return ansiToUTF8(raw)
	}
	return raw
}

func utf16ToUTF8(b []byte, order binary.ByteOrder) []byte {
	units := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		units = append(units, order.Uint16(b[i:]))
	}
	return []byte(string(utf16.Decode(units)))
}

// jsonErrorPosition turns a byte offset into a line:col prefix, since the raw
// offset in encoding/json's message is useless when staring at a text editor.
//
// The offset is the number of bytes read when the error was noticed, so the
// last of them is the one to point at: the offending character, or the end of a
// value of the wrong type. Only when the file ends too early is there no such
// byte, and the position is the end itself.
func jsonErrorPosition(raw []byte, err error) string {
	var offset int64 = -1
	switch e := err.(type) {
	case *json.SyntaxError:
		offset = e.Offset - 1
		if e.Error() == "unexpected end of JSON input" {
			offset = e.Offset
		}
	case *json.UnmarshalTypeError:
		offset = e.Offset - 1
	}
	if offset < 0 || offset > int64(len(raw)) {
		return "config"
	}
	line, col := 1, 1
	for _, r := range string(raw[:offset]) { // characters, which is what editors count
		if r == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return fmt.Sprintf("line %d col %d", line, col)
}

// warnUnknownKeys reports the keys encoding/json drops without a word because
// no field has their name. Without it a misspelled "elevatd" passes
// --config-check and simply does nothing. It stays a warning, so that a config
// written for a later build still opens.
func (c *Config) warnUnknownKeys(raw []byte) {
	root, err := decodeOrdered(json.NewDecoder(bytes.NewReader(raw)))
	if err != nil {
		return // not reached: the same bytes have just been decoded
	}
	c.checkKeys(root, reflect.TypeFor[Config](), "")
}

func (c *Config) checkKeys(v any, t reflect.Type, where string) {
	obj, ok := v.(*orderedObject)
	if !ok {
		return
	}
	prefix := ""
	if where != "" {
		prefix = where + ": "
	}
	fields := jsonFields(t)
	for i, key := range obj.keys {
		name := strings.ToLower(key) // encoding/json ignores case, too
		field, known := fields[name]
		if !known {
			if !isCommentKey(key) {
				c.warn("%sunknown key %q, ignored", prefix, key)
			}
			continue
		}
		list, isList := obj.vals[i].([]any)
		if !isList || field.Kind() != reflect.Slice || field.Elem().Kind() != reflect.Struct {
			continue
		}
		// Named as in the other warnings: "[0].items[1]", "launchers[0]".
		path := strings.TrimPrefix(where+"."+name, ".")
		if path == "items" {
			path = ""
		}
		for j, e := range list {
			c.checkKeys(e, field.Elem(), fmt.Sprintf("%s[%d]", path, j))
		}
	}
}

// jsonFields maps the lowercased JSON names of a struct to its fields' types.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	m := make(map[string]reflect.Type, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		if name := f.Tag.Get("json"); name != "" && name != "-" {
			m[strings.ToLower(name)] = f.Type
		}
	}
	return m
}

// isCommentKey reports whether a key is nobody's typo: "$schema", and the
// "_comment" and "//" keys people use because JSON has no comments.
func isCommentKey(key string) bool {
	return strings.HasPrefix(key, "$") || strings.HasPrefix(key, "_") || strings.HasPrefix(key, "//")
}

func (c *Config) normalize() {
	if c.IconSize < 1 || c.IconSize > maxIconSize {
		size := int32(maxIconSize)
		if c.IconSize < 1 {
			size = defaultIconSize
		}
		c.warn("iconSize: %d is not between 1 and %d, using %d", c.IconSize, maxIconSize, size)
		c.IconSize = size
	}
	c.Theme = normEnum(c, "theme", c.Theme, "auto", "auto", "dark", "light")
	c.Anchor = normEnum(c, "anchor", c.Anchor, "taskbar", "taskbar", "cursor")
	c.Language = strings.ToLower(strings.TrimSpace(c.Language))
	if c.Language == "" {
		c.Language = "auto"
	}
	if c.TrayIcon == nil {
		t := true
		c.TrayIcon = &t
	}
	c.Items = c.normItems(c.Items, "")
	c.normLaunchers()
}

// normLaunchers validates the flat launchers list the same way normItems handles
// a menu level, minus submenus and separators. An entry with no id is dropped
// with a warning: the id is the key --launch resolves and the shortcut's
// AppUserModelID is derived from, so a launcher without one is unusable.
func (c *Config) normLaunchers() {
	out := make([]Launcher, 0, len(c.Launchers))
	for i := range c.Launchers {
		l := c.Launchers[i]
		l.index = i
		where := fmt.Sprintf("launchers[%d]", i)

		l.Id = strings.TrimSpace(l.Id)
		l.Label = expandEnv(l.Label)
		l.Exec = expandEnv(l.Exec)
		l.AppID = strings.TrimSpace(l.AppID)
		l.Special = strings.TrimSpace(l.Special)
		l.Icon = expandEnv(l.Icon)
		l.Cwd = expandEnv(l.Cwd)
		for j := range l.Args {
			l.Args[j] = expandEnv(l.Args[j])
		}

		if l.Id == "" {
			c.warn("%s: missing id, skipped", where)
			continue
		}

		// A launcher resolves a special exactly as a menu item does; the id stays
		// the launcher's own, since that is what --launch and the pinned
		// shortcut's AppUserModelID are keyed on.
		if l.Special != "" {
			e, ok := lookupSpecial(l.Special)
			if !ok {
				c.warn("%s (%q): unknown special %q, skipped", where, l.Id, l.Special)
				continue
			}
			if l.Exec != "" || l.AppID != "" {
				c.warn("%s (%q): both special and exec/appId given, using special", where, l.Id)
				l.Exec, l.AppID = "", ""
			}
			if l.Label == "" {
				l.Label = specialLabel(e)
			}
			exec, args, icon := e.resolved()
			if l.Icon == "" {
				l.Icon = icon
			}
			switch e.kind {
			case kindExec:
				l.Exec = exec
				if len(l.Args) == 0 {
					l.Args = args
				}
				l.Special = ""
			case kindAction:
				l.Special = e.id
				if l.Confirm == nil {
					d := confirmDefault(e.id)
					l.Confirm = &d
				}
				if l.Elevated {
					c.warn("%s (%q): elevated does not apply to a power action", where, l.Id)
				}
			case kindDyn:
				// A launcher is a flat target by definition; there is nowhere for
				// a submenu to open from a taskbar button.
				c.warn("%s (%q): special %q is a submenu and cannot be a launcher, skipped",
					where, l.Id, e.id)
				continue
			default:
				c.warn("%s (%q): special %q is not available in this build, skipped",
					where, l.Id, e.id)
				continue
			}
		}

		// exec and appId are two ways to name the same target; appId wins, exactly
		// as it does for a menu Item.
		if l.AppID != "" && l.Exec != "" {
			c.warn("%s (%q): both exec and appId given, using appId", where, l.Id)
			l.Exec = ""
		}
		if l.Exec == "" && l.AppID == "" && l.Special == "" {
			c.warn("%s (%q): no exec, appId or special, skipped", where, l.Id)
			continue
		}

		// A surviving Special is always a power action here.
		if l.Confirm != nil && l.Special == "" {
			c.warn("%s (%q): confirm only applies to a power action", where, l.Id)
		}
		if l.Elevated && l.Special == "" && !canElevate(&node{exec: l.Exec, appID: l.AppID}) {
			c.warn("%s (%q): elevated does not apply to a folder or a URL", where, l.Id)
		}

		switch strings.ToLower(l.Show) {
		case "", "normal":
			l.Show = "normal"
		case "minimized", "maximized", "hidden":
			l.Show = strings.ToLower(l.Show)
		default:
			c.warn("%s (%q): unknown show %q, using \"normal\"", where, l.Id, l.Show)
			l.Show = "normal"
		}

		out = append(out, l)
	}
	c.Launchers = out
	c.warnLauncherCollisions()
}

// warnLauncherCollisions reports launchers whose ids differ but map to the same
// taskbar identity or the same shortcut file. aumid() folds every character
// outside [A-Za-z0-9] to '_', so "my app", "my-app" and "my.app" are one
// AppUserModelID and their pinned buttons merge into one; sanitizeFileName folds
// the characters Windows forbids in a file name, so "a:b" and "a?b" write the
// same .lnk. The derivation itself cannot change -- that would orphan every
// existing pin -- so the collision is made visible instead.
func (c *Config) warnLauncherCollisions() {
	byAUMID := map[string]string{}
	byFile := map[string]string{}
	for _, l := range c.Launchers {
		where := fmt.Sprintf("launchers[%d] (%q)", l.index, l.Id)
		if first, ok := byAUMID[aumid(l.Id)]; ok {
			if first == l.Id {
				c.warn("%s: duplicate id; --launch only ever finds the first", where)
			} else {
				c.warn("%s: same taskbar identity as %q (ids differ only in punctuation), pinned buttons would merge", where, first)
			}
		} else {
			byAUMID[aumid(l.Id)] = l.Id
		}
		file := strings.ToLower(sanitizeFileName(l.Id))
		if first, ok := byFile[file]; ok && first != l.Id {
			c.warn("%s: same shortcut file name as %q, --make-launchers would overwrite it", where, first)
		} else if !ok {
			byFile[file] = l.Id
		}
	}
}

// findLauncher resolves the key --launch / --make-launcher was given: id first,
// then label as a fallback, so a stable id is preferred but a unique label still
// works.
func findLauncher(c *Config, key string) (Launcher, bool) {
	for _, l := range c.Launchers {
		if l.Id == key {
			return l, true
		}
	}
	for _, l := range c.Launchers {
		if l.Label == key {
			return l, true
		}
	}
	return Launcher{}, false
}

func normEnum(c *Config, field, v, def string, allowed ...string) string {
	if v == "" {
		return def
	}
	lv := strings.ToLower(v)
	for _, a := range allowed {
		if lv == a {
			return lv
		}
	}
	c.warn("%s: unknown value %q, using %q", field, v, def)
	return def
}

func (c *Config) warn(format string, args ...any) {
	c.Warnings = append(c.Warnings, fmt.Sprintf(format, args...))
}

// normItems validates one level of the tree and recurses. Unknown "type"
// values are dropped with a warning rather than failing the whole file -- that
// is what keeps the schema forward-compatible with menuApp's special codes.
func (c *Config) normItems(items []Item, path string) []Item {
	out := make([]Item, 0, len(items))
	for i := range items {
		it := items[i]
		where := fmt.Sprintf("%s[%d]", path, i)

		it.Type = strings.ToLower(strings.TrimSpace(it.Type))
		switch it.Type {
		case "", "item":
			it.Type = "item"
		case "separator":
			out = append(out, it)
			continue
		default:
			c.warn("%s: unknown type %q, skipped", where, it.Type)
			continue
		}

		it.Label = expandEnv(it.Label)
		it.Exec = expandEnv(it.Exec)
		it.AppID = strings.TrimSpace(it.AppID)
		it.Special = strings.TrimSpace(it.Special)
		it.Folder = expandEnv(it.Folder)
		it.Icon = expandEnv(it.Icon)
		it.Cwd = expandEnv(it.Cwd)
		for j := range it.Args {
			it.Args[j] = expandEnv(it.Args[j])
		}

		// A special is resolved before the label check, because supplying the
		// label is half of what the catalog is for -- {"special": "taskManager"}
		// with no label at all is the shortest useful entry there is.
		if it.Special != "" && len(it.Items) > 0 {
			// Named without a label here on purpose: the catalog label is not
			// applied when the special is discarded, so there is nothing to quote.
			c.warn("%s: items given with special %q, ignoring special", where, it.Special)
			it.Special = ""
		}
		if it.Special != "" {
			e, ok := lookupSpecial(it.Special)
			if !ok {
				// Same forward-compatibility policy as an unknown type: a config
				// written for a later build still opens, minus the entry it names.
				c.warn("%s: unknown special %q, skipped", where, it.Special)
				continue
			}
			if it.Label == "" {
				it.Label = specialLabel(e)
			}
			exec, args, icon := e.resolved()
			if it.Icon == "" {
				it.Icon = icon
			}
			if it.Exec != "" || it.AppID != "" {
				c.warn("%s (%q): both special and exec/appId given, using special", where, it.Label)
				it.Exec, it.AppID = "", ""
			}
			switch e.kind {
			case kindExec:
				it.Exec = exec
				if len(it.Args) == 0 {
					it.Args = args
				}
				// Fully desugared: nothing downstream needs to know this entry
				// began life as a special, which is why the catalog costs
				// buildNodes, launch and --config-check no changes at all.
				it.Special = ""
			case kindAction:
				// Survives normalisation as a live special: there is no exec to
				// desugar into, so buildNodes attaches the built-in instead.
				it.Special = e.id
				if it.Confirm == nil {
					d := confirmDefault(e.id)
					it.Confirm = &d
				}
			case kindDyn:
				it.Special = e.id
				c.HasDynamic = true
			default:
				c.warn("%s (%q): special %q is not available in this build, skipped",
					where, it.Label, e.id)
				continue
			}
		}

		// folder turns the entry into a submenu enumerated when it is opened.
		// items wins over it for the same reason it wins over special: an
		// explicit list is never something to second-guess.
		if it.Folder != "" && len(it.Items) > 0 {
			c.warn("%s: items given with folder, ignoring folder", where)
			it.Folder = ""
		}
		if it.Folder != "" && it.Special != "" {
			c.warn("%s: special given with folder, ignoring folder", where)
			it.Folder = ""
		}
		if it.Folder != "" {
			if it.Label == "" {
				it.Label = folderLabel(it.Folder)
			}
			if it.Exec != "" || it.AppID != "" {
				c.warn("%s (%q): both folder and exec/appId given, using folder", where, it.Label)
				it.Exec, it.AppID = "", ""
			}
			c.HasDynamic = true
		}

		// This file warns about every key that will be ignored, so these have to
		// as well -- and the test is what the key actually applies to, not
		// merely that some special is present. depth and sort belong to a
		// directory listing, limit to any listing, confirm to a power action;
		// asking for one on the wrong kind of entry is a silent no-op otherwise.
		//
		// The values themselves are deliberately left unclamped here: the clamp
		// lives in dynSourceFor, which is the only thing that reads them, and
		// having it in one place means a changed default cannot disagree with
		// itself. A plain exec entry keeps depth 0 rather than a meaningless 1.
		if it.Depth != 0 && !it.listsADirectory() {
			c.warn("%s (%q): depth only applies to a folder submenu", where, it.Label)
		}
		if it.Sort != "" && !it.listsADirectory() {
			c.warn("%s (%q): sort only applies to a folder submenu", where, it.Label)
		}
		if it.Limit != 0 && !it.takesLimit() {
			c.warn("%s (%q): limit only applies to a submenu that lists a folder, the apps, the drives or the Control Panel", where, it.Label)
		}
		if it.Depth < 0 {
			c.warn("%s (%q): depth %d is below the minimum of 1, using %d", where, it.Label, it.Depth, defaultDepth)
		}
		if it.Depth > maxDepth {
			c.warn("%s (%q): depth %d exceeds the maximum of %d", where, it.Label, it.Depth, maxDepth)
		}
		if it.Limit < 0 {
			c.warn("%s (%q): limit %d is below the minimum of 1, using %d", where, it.Label, it.Limit, defaultLimit)
		}
		if it.Limit > maxLimit {
			c.warn("%s (%q): limit %d exceeds the maximum of %d", where, it.Label, it.Limit, maxLimit)
		}

		switch strings.ToLower(it.Sort) {
		case "", "nameasc":
			it.Sort = sortNameAsc
		case "namedesc":
			it.Sort = sortNameDesc
		case "typeasc":
			it.Sort = sortTypeAsc
		case "typedesc":
			it.Sort = sortTypeDesc
		case "sizeasc":
			it.Sort = sortSizeAsc
		case "sizedesc":
			it.Sort = sortSizeDesc
		case "createdasc":
			it.Sort = sortCreatedAsc
		case "createddesc":
			it.Sort = sortCreatedDesc
		case "modifiedasc":
			it.Sort = sortModifiedAsc
		case "modifieddesc":
			it.Sort = sortModifiedDesc
		default:
			c.warn("%s (%q): unknown sort %q, using %q", where, it.Label, it.Sort, sortNameAsc)
			it.Sort = sortNameAsc
		}

		if it.Confirm != nil && !it.isPowerAction() {
			c.warn("%s (%q): confirm only applies to a power action", where, it.Label)
		}

		// elevated belongs to something that is launched. A submenu, a folder
		// listing and a power action launch nothing themselves, and the entries
		// below a submenu do not inherit it: Ctrl+Shift+click is the way to
		// elevate one of those on the spot. A surviving Special is always one
		// of these two kinds, since a kindExec special has been desugared.
		if it.Elevated {
			if len(it.Items) > 0 || it.Folder != "" || it.Special != "" {
				c.warn("%s (%q): elevated only applies to an entry that launches something", where, it.Label)
			} else if (it.Exec != "" || it.AppID != "") && !canElevate(&node{exec: it.Exec, appID: it.AppID}) {
				c.warn("%s (%q): elevated does not apply to a folder or a URL", where, it.Label)
			}
		}

		if it.OpenAll && len(it.Items) == 0 {
			c.warn("%s (%q): openAll only applies to a submenu with items", where, it.Label)
		}

		if it.Label == "" {
			c.warn("%s: missing label, skipped", where)
			continue
		}

		if len(it.Items) > 0 {
			if it.Exec != "" || it.AppID != "" {
				c.warn("%s (%q): items given with exec/appId, ignoring exec/appId", where, it.Label)
				it.Exec, it.AppID = "", ""
			}
			it.Items = c.normItems(it.Items, where+".items")
			if len(it.Items) == 0 {
				c.warn("%s (%q): submenu has no usable entries, skipped", where, it.Label)
				continue
			}
			out = append(out, it)
			continue
		}

		// appId names a Microsoft Store app by its AppUserModelID; it is turned
		// into a shell:AppsFolder target at launch. exec and appId are two ways
		// to say the same thing, so if both are given appId wins, matching how
		// items overrides exec.
		if it.AppID != "" && it.Exec != "" {
			c.warn("%s (%q): both exec and appId given, using appId", where, it.Label)
			it.Exec = ""
		}

		// A surviving Special is a built-in or a dynamic submenu, and a folder is
		// a submenu; none of them has an exec by nature.
		if it.Exec == "" && it.AppID == "" && it.Special == "" && it.Folder == "" {
			c.warn("%s (%q): no exec, appId, special, folder or items, skipped", where, it.Label)
			continue
		}

		switch strings.ToLower(it.Show) {
		case "", "normal":
			it.Show = "normal"
		case "minimized", "maximized", "hidden":
			it.Show = strings.ToLower(it.Show)
		default:
			c.warn("%s (%q): unknown show %q, using \"normal\"", where, it.Label, it.Show)
			it.Show = "normal"
		}

		out = append(out, it)
	}
	return out
}

func (it Item) showCmd() int32    { return showCmdOf(it.Show) }
func (l Launcher) showCmd() int32 { return showCmdOf(l.Show) }

// confirms reports whether this entry asks before acting. Normalisation always
// fills Confirm in for a power special, so nil here means "not a power entry".
func (it Item) confirms() bool    { return it.Confirm != nil && *it.Confirm }
func (l Launcher) confirms() bool { return l.Confirm != nil && *l.Confirm }

// folderLabel names a folder entry that has no label: after the folder, or for a
// drive or a network share, which has no name in its path, C:\ or \\server\share.
func folderLabel(path string) string {
	path = filepath.Clean(path)
	vol, name := filepath.VolumeName(path), filepath.Base(path)
	switch {
	case vol == "" || name != `\` && name != ".":
		return name
	case strings.HasPrefix(vol, `\\`):
		return vol
	default:
		return vol + `\`
	}
}

// isPowerAction, listsADirectory and takesLimit answer "does this key apply
// here", which is what the ignored-key warnings need. They are asked during
// normalisation, at which point a kindExec special has already been desugared
// away and a surviving Special names either an action or a submenu.
func (it Item) isPowerAction() bool {
	_, ok := powerOpFor(it.Special)
	return ok
}

func (it Item) listsADirectory() bool {
	if it.Folder != "" {
		return true
	}
	e, ok := lookupSpecial(it.Special)
	return ok && e.kind == kindDyn && e.dynKind == dynFolder
}

// takesLimit is true for every submenu cut off at limit: a folder, but also the
// shell's lists, such as the installed apps. The settings pages are a fixed set.
func (it Item) takesLimit() bool {
	if it.Folder != "" {
		return true
	}
	e, ok := lookupSpecial(it.Special)
	return ok && e.kind == kindDyn && e.dynKind != dynSettings
}

func showCmdOf(show string) int32 {
	switch show {
	case "minimized":
		return showMinimized
	case "maximized":
		return showMaximized
	case "hidden":
		return showHidden
	default:
		return showNormal
	}
}

// expandEnv expands Windows-style %VAR% references. Unset variables are left
// verbatim so a typo is visible in the menu instead of silently vanishing. A
// percent sign that starts no variable is an ordinary character, and the next
// one may start one: "50% of %VAR%", or a URL with a %20 in front of it.
func expandEnv(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] != '%' {
			b.WriteByte(s[i])
			i++
			continue
		}
		end := strings.IndexByte(s[i+1:], '%')
		if end < 0 {
			b.WriteString(s[i:])
			break
		}
		name := s[i+1 : i+1+end]
		if name == "" { // "%%" -> literal percent
			b.WriteByte('%')
			i += 2
			continue
		}
		if v, ok := os.LookupEnv(name); ok {
			b.WriteString(v)
			i += end + 2
		} else {
			b.WriteByte('%')
			i++
		}
	}
	return b.String()
}
