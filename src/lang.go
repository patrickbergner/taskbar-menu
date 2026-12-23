//go:build windows

package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// StringTable is every user-visible string this program produces outside of
// config.json itself: the tray menu, the config-error/warning menu,
// notifications, the tray tooltip, the power-action confirmation dialogs, and
// the default labels for special.go's catalog and settingsPages (the
// Specials/SettingsGroups/SettingsPages fields below). It does not cover
// config.json's own entries -- those always show whatever label the config
// gives them, which wins over every field here.
//
// A field whose name ends in "Format" is a fmt.Sprintf template; a
// translation may reorder which placeholder fills which slot with Go's
// explicit-index syntax (%[2]s ... %[1]s) if word order needs it, but must
// keep the same verbs and the same count -- Sprintf fills them positionally.
//
// The product name ("TaskbarMenu") is deliberately not a field: it is the
// windowTitle constant and stays that literal string in every language.
type StringTable struct {
	TrayShowMenu     string `json:"trayShowMenu"`
	TrayReloadConfig string `json:"trayReloadConfig"`
	TrayEditConfig   string `json:"trayEditConfig"`
	TrayExit         string `json:"trayExit"`

	ErrorConfigError string `json:"errorConfigError"`
	ErrorOpenConfig  string `json:"errorOpenConfig"`
	ErrorReload      string `json:"errorReload"`
	ErrorNoEntries   string `json:"errorNoEntries"` // %s = config file name
	WarningFormat    string `json:"warningFormat"`  // %d = warning count

	OpenAll          string `json:"openAll"`
	OpenFolderFormat string `json:"openFolderFormat"` // %s = the entry's own label
	EmptyFolder      string `json:"emptyFolder"`
	More             string `json:"more"`

	NotifyLaunchFailedFormat     string `json:"notifyLaunchFailedFormat"`     // %s label, %s error
	NotifyOpenFailedFormat       string `json:"notifyOpenFailedFormat"`       // %s file, %s error
	NotifyConfigErrorFormat      string `json:"notifyConfigErrorFormat"`      // %s error
	NotifyReloadedWarningsFormat string `json:"notifyReloadedWarningsFormat"` // %s file, %d count
	NotifyReloadedFormat         string `json:"notifyReloadedFormat"`         // %s file
	NotifyPowerFailedFormat      string `json:"notifyPowerFailedFormat"`      // %s verb, %s error

	// LaunchCannotElevate stands in for Windows' own error text when an entry
	// asked to run as administrator has no way to (a document, typically). It
	// follows "<target>: " inside NotifyLaunchFailedFormat's %s error.
	LaunchCannotElevate string `json:"launchCannotElevate"`

	TooltipFormat         string `json:"tooltipFormat"`         // %s brand, %s file
	TooltipErrorFormat    string `json:"tooltipErrorFormat"`    // %s brand, %s file
	TooltipWarningsFormat string `json:"tooltipWarningsFormat"` // %s brand, %s file, %d count

	PowerPromptSignOut   string `json:"powerPromptSignOut"`
	PowerPromptRestart   string `json:"powerPromptRestart"`
	PowerPromptShutdown  string `json:"powerPromptShutdown"`
	PowerPromptSleep     string `json:"powerPromptSleep"`
	PowerPromptHibernate string `json:"powerPromptHibernate"`
	PowerPromptLock      string `json:"powerPromptLock"`

	// Verbs substituted into NotifyPowerFailedFormat, so "Could not shut
	// down" reads naturally instead of leaking the internal catalog id
	// ("shutdown") into a translated sentence.
	PowerVerbLock      string `json:"powerVerbLock"`
	PowerVerbSignOut   string `json:"powerVerbSignOut"`
	PowerVerbRestart   string `json:"powerVerbRestart"`
	PowerVerbShutdown  string `json:"powerVerbShutdown"`
	PowerVerbSleep     string `json:"powerVerbSleep"`
	PowerVerbHibernate string `json:"powerVerbHibernate"`

	// Specials, SettingsGroups and SettingsPages are the exhaustive label
	// source for special.go's catalog: special.go carries no English text of
	// its own (see specialEntry/settingsPage), so every id/uri/group here
	// must resolve for every shipped language; en.json is the authoritative
	// copy and de.json a full, standalone translation, not a delta over it.
	// Keyed by each catalog's own stable identifier (specialEntry.id,
	// settingsPage.group, settingsPage.uri), never by English text. The
	// user's own label in config.json always wins regardless of what these
	// maps hold.
	Specials       map[string]string `json:"specials,omitempty"`
	SettingsGroups map[string]string `json:"settingsGroups,omitempty"`
	SettingsPages  map[string]string `json:"settingsPages,omitempty"`
}

//go:embed lang/*.json
var embeddedLang embed.FS

var ui = englishDefaults()

func englishDefaults() StringTable {
	var s StringTable
	raw, err := embeddedLang.ReadFile("lang/en.json")
	if err != nil {
		panic("lang: embedded lang/en.json missing: " + err.Error())
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		panic("lang: embedded lang/en.json malformed: " + err.Error())
	}
	return s
}

// detectDisplayLanguage is a seam so a test can supply a language without
// depending on the real API or the test host's own language -- the same
// reasoning as the powerExec seam in power.go.
var detectDisplayLanguage = func() string { return getUserDisplayLanguage() }

// langResolution is what resolveLanguage decided.
type langResolution struct {
	strings    StringTable
	tag        string        // resolved tag; "en" on any fallback
	watch      []watchedFile // external files the choice depends on, there or not
	warning    string        // non-fatal problem worth a config warning; "" if none
	unresolved bool          // an explicit (non-"auto") request could not be honoured at all
}

// watchedFile is a file and what it looked like just before it was read, so an
// edit made in between is noticed as well.
type watchedFile struct {
	path  string
	stamp stamp
}

func (w watchedFile) changed() bool { return !statStamp(w.path).equal(w.stamp) }

// resolveLanguage decides which language to use and loads it. Always returns
// a complete, usable StringTable -- any failure (no match, unreadable file,
// malformed JSON, a failed locale query) degrades to embedded English, so it
// can never block startup or blank out the menu.
//
// Every external file asked for along the way is in watch, including one that
// does not exist or is broken: writing or fixing it is exactly what should be
// picked up by the next show.
//
// setting is Config.Language ("auto", or an explicit tag); exeDir is the
// directory external lang/<tag>.json files resolve against (filepath.Dir of
// the exe -- the same rule config.json's own folder uses; see
// defaultConfigPath in main.go). exeDir is "" when the exe path is unknown,
// in which case only embedded languages are considered.
func resolveLanguage(setting, exeDir string) langResolution {
	req := strings.ToLower(strings.TrimSpace(setting))
	explicit := req != "" && req != "auto"
	if !explicit {
		req = strings.ToLower(detectDisplayLanguage())
	}

	var r langResolution
	for tag := req; tag != ""; tag = parentTag(tag) {
		if r.try(tag, exeDir) {
			return r
		}
	}
	r.try("en", exeDir) // always succeeds: lang/en.json is always embedded
	r.unresolved = explicit
	return r
}

// parentTag drops the last part of a language tag: "zh-hans-cn" -> "zh-hans"
// -> "zh" -> "".
func parentTag(tag string) string {
	return tag[:max(strings.LastIndexByte(tag, '-'), 0)]
}

// try loads one language and reports whether there is one by that tag.
func (r *langResolution) try(tag, exeDir string) bool {
	file := watchedFile{}
	if exeDir != "" {
		file.path = filepath.Join(exeDir, "lang", tag+".json")
		file.stamp = statStamp(file.path)
	}
	s, found, err := loadLangTag(tag, file.path)
	if err != nil {
		if r.warning == "" {
			r.warning = fmt.Sprintf("language: ignoring lang/%s.json: %v", tag, err)
		}
		if isReadError(err) {
			file.stamp = stamp{} // locked, say: read it again as soon as possible
		}
	}
	if file.path != "" {
		r.watch = append(r.watch, file)
	}
	if found {
		r.strings, r.tag = s, tag
	}
	return found
}

// loadLangTag layers one language's StringTable: embedded English defaults,
// then an embedded lang/<tag>.json if the binary ships one, then the external
// file at path if there is one -- each layer only overwriting the keys it
// actually sets. Mirrors decodeConfig's own defaults-then-decode pattern: a
// struct pre-populated with defaults, decoded onto, so an absent key keeps its
// prior value.
//
// found reports whether at least one layer beyond English applied. err is what
// is wrong with an external file, which then has no effect at all.
func loadLangTag(tag, path string) (s StringTable, found bool, err error) {
	s, found = embeddedLangTable(tag)
	if path == "" {
		return s, found, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, found, nil
	}
	if err != nil {
		return s, found, err
	}
	raw = decodeText(raw)
	// Onto a table of its own: a value of the wrong type is only reported after
	// all the others have been filled in, so s would be left half translated.
	external, _ := embeddedLangTable(tag)
	if err := json.Unmarshal(raw, &external); err != nil {
		return s, found, fmt.Errorf("%s: %w", jsonErrorPosition(raw, err), err)
	}
	return external, true, nil
}

// embeddedLangTable is the table for a tag as the binary ships it. found is
// false when it ships none, and the table is the English one.
func embeddedLangTable(tag string) (s StringTable, found bool) {
	s = englishDefaults()
	raw, err := embeddedLang.ReadFile("lang/" + tag + ".json")
	if err != nil {
		return s, false
	}
	found = json.Unmarshal(raw, &s) == nil
	return s, found
}

// isReadError reports whether a file could not be read, as opposed to holding
// something that makes no sense.
func isReadError(err error) bool {
	var pathErr *fs.PathError
	return errors.As(err, &pathErr)
}

// loadConfigLocalized loads a config with its own language in effect. The
// language is resolved and installed into ui between decoding and
// normalisation, because normalisation is what names a special that has no
// label of its own -- doing it afterwards left those labels in whatever
// language the previous load had, i.e. English on every fresh start.
//
// ui is set even when the file fails to parse (to the "auto" language), so the
// error menu is in the user's language. exeDir is where external lang/<tag>.json
// files are looked up; "" restricts the choice to the embedded languages.
func loadConfigLocalized(path, exeDir string) (*Config, langResolution, error) {
	cfg, err := decodeConfig(path)
	if err != nil {
		lr := resolveLanguage("auto", exeDir)
		ui = lr.strings
		return nil, lr, err
	}
	lr := resolveLanguage(cfg.Language, exeDir)
	ui = lr.strings
	cfg.normalize()
	switch {
	case lr.warning != "": // says more than "not found" when both are true
		cfg.warn("%s", lr.warning)
	case lr.unresolved:
		cfg.warn("language: %q not found, using English", cfg.Language)
	}
	return cfg, lr, nil
}

// exeDirOrEmpty is the directory external language files resolve against.
func exeDirOrEmpty() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	return ""
}

// specialLabel returns the active language's label for a catalog entry --
// called only where the config gave no explicit label of its own. special.go
// carries no English text, so this always reads ui.Specials; e.id is the
// fallback only for the impossible case of an id missing from en.json
// entirely (a build defect englishDefaults' own tests would already have
// caught), so a gap is visible and debuggable rather than a blank menu item.
func specialLabel(e specialEntry) string {
	if t, ok := ui.Specials[e.id]; ok && t != "" {
		return t
	}
	return e.id
}

// settingsGroupLabel returns the active language's label for one of the
// allSettings submenu's group headers. As with specialLabel, special.go
// carries no English text for a group, so this always reads
// ui.SettingsGroups; the identifier is the fallback only for a group missing
// from en.json entirely.
func settingsGroupLabel(group string) string {
	if t, ok := ui.SettingsGroups[group]; ok && t != "" {
		return t
	}
	return group
}

// settingsPageLabel returns the active language's label for one
// settingsPages entry. As with specialLabel, special.go carries no English
// text for a page, so this always reads ui.SettingsPages; the uri is the
// fallback only for an id missing from en.json entirely.
func settingsPageLabel(s settingsPage) string {
	if t, ok := ui.SettingsPages[s.uri]; ok && t != "" {
		return t
	}
	return s.uri
}
