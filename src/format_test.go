//go:build windows

package main

import (
	"os"
	"testing"
)

func TestFormatConfigCollapsesLeafEntries(t *testing.T) {
	path := writeConfig(t, `{"items":[{"label":"ExplorerPatcher","exec":"C:\\Windows\\System32\\rundll32.exe","args":["C:\\Program Files\\ExplorerPatcher\\ep_gui.dll","ZZGUI"],"icon":"%SystemRoot%\\System32\\shell32.dll,25"}]}`)

	if code := formatConfig(path); code != 0 {
		t.Fatalf("formatConfig returned %d", code)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n" +
		"    \"items\": [\n" +
		"        { \"label\": \"ExplorerPatcher\", \"exec\": \"C:\\\\Windows\\\\System32\\\\rundll32.exe\", \"args\": [\"C:\\\\Program Files\\\\ExplorerPatcher\\\\ep_gui.dll\", \"ZZGUI\"], \"icon\": \"%SystemRoot%\\\\System32\\\\shell32.dll,25\" }\n" +
		"    ]\n" +
		"}\n"
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// An entry with a nested "items" submenu must stay expanded -- collapsing it
// onto one line would make the submenu unreadable and defeats the purpose of
// formatting at all.
func TestFormatConfigExpandsSubmenus(t *testing.T) {
	path := writeConfig(t, `{"items":[{"label":"Sub","items":[{"label":"Child","exec":"a.exe"}]}]}`)

	if code := formatConfig(path); code != 0 {
		t.Fatalf("formatConfig returned %d", code)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n" +
		"    \"items\": [\n" +
		"        {\n" +
		"            \"label\": \"Sub\",\n" +
		"            \"items\": [\n" +
		"                { \"label\": \"Child\", \"exec\": \"a.exe\" }\n" +
		"            ]\n" +
		"        }\n" +
		"    ]\n" +
		"}\n"
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Key order is part of the source file, not something LoadConfig's struct
// tags get to decide -- formatting must not silently reorder fields.
func TestFormatConfigPreservesKeyOrder(t *testing.T) {
	path := writeConfig(t, `{"items":[{"exec":"a.exe","label":"A"}]}`)

	if code := formatConfig(path); code != 0 {
		t.Fatalf("formatConfig returned %d", code)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n    \"items\": [\n        { \"exec\": \"a.exe\", \"label\": \"A\" }\n    ]\n}\n"
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Once formatted, a second pass must be a no-op -- otherwise every
// --config-format run after the first would keep touching the file's mtime
// for no reason.
func TestFormatConfigIsIdempotent(t *testing.T) {
	path := writeConfig(t, `{"items":[{"label":"A","exec":"a.exe"}]}`)

	if code := formatConfig(path); code != 0 {
		t.Fatalf("first formatConfig returned %d", code)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if code := formatConfig(path); code != 0 {
		t.Fatalf("second formatConfig returned %d", code)
	}
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Errorf("formatting was not idempotent:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
}

func TestFormatConfigSyntaxError(t *testing.T) {
	path := writeConfig(t, `{"items":[`)
	if code := formatConfig(path); code == 0 {
		t.Fatal("expected a non-zero exit for invalid JSON")
	}
}

// Formatting rewrites the file, so a file with something wrong in it has to be
// left as it is. Content after the first value used to be cut off instead.
func TestFormatConfigLeavesAFaultyFileAlone(t *testing.T) {
	for _, body := range []string{
		"{\"items\": [{\"label\":\"A\",\"exec\":\"a.exe\"}]},\n\"launchers\": [{\"id\":\"l\",\"exec\":\"b.exe\"}]}",
		"{\"items\": []} {\"launchers\": []}",
		"{\"items\": []",
		"",
	} {
		path := writeConfig(t, body)
		if code := formatConfig(path); code == 0 {
			t.Errorf("%q: exit code 0, want a failure", body)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != body {
			t.Errorf("%q was changed to %q (%v)", body, got, err)
		}
	}
}

// A key given twice is a mistake to point out, not one to clean up by dropping
// what the first one holds.
func TestFormatConfigKeepsDuplicateKeys(t *testing.T) {
	path := writeConfig(t, `{"items":[],"items":[{"label":"A","exec":"a.exe","exec":"b.exe"}]}`)
	if code := formatConfig(path); code != 0 {
		t.Fatalf("formatConfig returned %d", code)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n    \"items\": [],\n    \"items\": [\n        { \"label\": \"A\", \"exec\": \"a.exe\", \"exec\": \"b.exe\" }\n    ]\n}\n"
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A file in the ANSI code page comes out as UTF-8 with its umlauts intact.
func TestFormatConfigConvertsANSI(t *testing.T) {
	path := writeConfig(t, string(ansiText(t, `{"items":[{"label":"Geräte","exec":"a.exe"}]}`)))
	if code := formatConfig(path); code != 0 {
		t.Fatalf("formatConfig returned %d", code)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "{\n    \"items\": [\n        { \"label\": \"Geräte\", \"exec\": \"a.exe\" }\n    ]\n}\n"; string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
