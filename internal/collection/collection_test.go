package collection

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rtwfroody/ditherforge/internal/palette"
)

// newTestManager builds a Manager rooted at a temp directory. NewManager
// writes to the real user config directory, so tests construct the Manager
// directly with the same embedded built-ins.
func newTestManager(t *testing.T) *Manager {
	t.Helper()
	builtins, err := loadBuiltins()
	if err != nil {
		t.Fatalf("loadBuiltins: %v", err)
	}
	if len(builtins) == 0 {
		t.Fatal("no built-in collections embedded")
	}
	return &Manager{builtins: builtins, dir: t.TempDir()}
}

func testEntries() []palette.InventoryEntry {
	return []palette.InventoryEntry{
		{Color: [3]uint8{0xFF, 0x00, 0x00}, TD: palette.DefaultTD, Label: "red"},
		{Color: [3]uint8{0x00, 0x00, 0xFF}, TD: palette.DefaultTD, Label: "blue"},
	}
}

// badNames are names that must never reach the filesystem: they either escape
// the collections directory or land somewhere List cannot enumerate.
var badNames = []string{
	"",
	"   ",
	"..",
	".",
	"../../config",
	"../evil",
	"sub/dir",
	`sub\dir`,
	"nul\x00byte",
	string(filepath.Separator) + "abs",
}

func TestValidateNameRejectsUnsafeNames(t *testing.T) {
	for _, name := range badNames {
		if err := validateName(name); err == nil {
			t.Errorf("validateName(%q) = nil, want error", name)
		}
	}
	for _, name := range []string{"Inventory", "My Colors", "a.b", "2024 Edition", "..dots"} {
		if err := validateName(name); err != nil {
			t.Errorf("validateName(%q) = %v, want nil", name, err)
		}
	}
}

func TestCreateRejectsUnsafeNames(t *testing.T) {
	m := newTestManager(t)
	for _, name := range badNames {
		if err := m.Create(name, testEntries()); err == nil {
			t.Errorf("Create(%q) = nil, want error", name)
		}
	}
	assertDirEmpty(t, m.dir)
	assertNoEscapedFiles(t, m.dir)
}

func TestSaveRejectsUnsafeNames(t *testing.T) {
	m := newTestManager(t)
	for _, name := range badNames {
		if err := m.Save(name, testEntries()); err == nil {
			t.Errorf("Save(%q) = nil, want error", name)
		}
	}
	assertDirEmpty(t, m.dir)
	assertNoEscapedFiles(t, m.dir)
}

func TestDeleteRejectsUnsafeNames(t *testing.T) {
	m := newTestManager(t)
	// A file outside the collections directory that traversal would target.
	outside := filepath.Join(filepath.Dir(m.dir), "config.txt")
	if err := os.WriteFile(outside, []byte("#FF0000 red\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range append(badNames, "../config") {
		if err := m.Delete(name); err == nil {
			t.Errorf("Delete(%q) = nil, want error", name)
		}
	}
	if _, err := os.Stat(outside); err != nil {
		t.Errorf("Delete removed a file outside the collections directory: %v", err)
	}
}

func TestRenameRejectsUnsafeNames(t *testing.T) {
	m := newTestManager(t)
	if err := m.Create("Mine", testEntries()); err != nil {
		t.Fatalf("Create: %v", err)
	}
	for _, name := range badNames {
		if err := m.Rename("Mine", name); err == nil {
			t.Errorf("Rename(Mine, %q) = nil, want error", name)
		}
		if err := m.Rename(name, "Other"); err == nil {
			t.Errorf("Rename(%q, Other) = nil, want error", name)
		}
	}
	if _, ok := m.Get("Mine"); !ok {
		t.Error("Mine went missing after rejected renames")
	}
	assertNoEscapedFiles(t, m.dir)
}

func TestCreateRejectsBuiltinName(t *testing.T) {
	m := newTestManager(t)
	builtin := m.builtins[0].Name
	if err := m.Create(builtin, testEntries()); err == nil {
		t.Fatalf("Create(%q) = nil, want error (would be shadowed by the built-in)", builtin)
	}
	// The built-in must still resolve to the built-in, with no orphan file left.
	col, ok := m.Get(builtin)
	if !ok || !col.BuiltIn {
		t.Errorf("Get(%q) = %+v, %v; want the built-in", builtin, col, ok)
	}
	assertDirEmpty(t, m.dir)
}

func TestRenameRejectsBuiltinName(t *testing.T) {
	m := newTestManager(t)
	builtin := m.builtins[0].Name
	if err := m.Create("Mine", testEntries()); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.Rename("Mine", builtin); err == nil {
		t.Fatalf("Rename(Mine, %q) = nil, want error", builtin)
	}
	if _, ok := m.Get("Mine"); !ok {
		t.Error("Mine went missing after a rejected rename")
	}
}

func TestCreateRenameDeleteRoundTrip(t *testing.T) {
	m := newTestManager(t)
	entries := testEntries()

	if err := m.Create("My Colors", entries); err != nil {
		t.Fatalf("Create: %v", err)
	}
	col, ok := m.Get("My Colors")
	if !ok {
		t.Fatal("Get(My Colors) not found after Create")
	}
	if len(col.Entries) != len(entries) {
		t.Fatalf("Get returned %d entries, want %d", len(col.Entries), len(entries))
	}
	if col.Entries[0].Color != entries[0].Color || col.Entries[0].Label != entries[0].Label {
		t.Errorf("entry 0 = %+v, want %+v", col.Entries[0], entries[0])
	}

	if err := m.Create("My Colors", entries); err == nil {
		t.Error("Create of an existing collection = nil, want error")
	}

	saved := append(entries, palette.InventoryEntry{
		Color: [3]uint8{0x00, 0xFF, 0x00}, TD: palette.DefaultTD, Label: "green",
	})
	if err := m.Save("My Colors", saved); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if col, _ := m.Get("My Colors"); len(col.Entries) != len(saved) {
		t.Errorf("after Save, Get returned %d entries, want %d", len(col.Entries), len(saved))
	}

	if err := m.Rename("My Colors", "Renamed"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, ok := m.Get("My Colors"); ok {
		t.Error("old name still resolves after Rename")
	}
	col, ok = m.Get("Renamed")
	if !ok {
		t.Fatal("Get(Renamed) not found after Rename")
	}
	if len(col.Entries) != len(saved) {
		t.Errorf("renamed collection has %d entries, want %d", len(col.Entries), len(saved))
	}

	if err := m.Delete("Renamed"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := m.Get("Renamed"); ok {
		t.Error("collection still resolves after Delete")
	}
	assertDirEmpty(t, m.dir)
}

// assertDirEmpty checks the collections directory holds no files.
func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	for _, e := range entries {
		t.Errorf("unexpected file in collections directory: %s", e.Name())
	}
}

// assertNoEscapedFiles checks nothing was written outside the collections
// directory (its parent is the test's temp root) or into a subdirectory.
func assertNoEscapedFiles(t *testing.T, dir string) {
	t.Helper()
	parent := filepath.Dir(dir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatalf("reading %s: %v", parent, err)
	}
	for _, e := range entries {
		if filepath.Join(parent, e.Name()) != dir {
			t.Errorf("file written outside the collections directory: %s", e.Name())
		}
	}
	inner, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	for _, e := range inner {
		if e.IsDir() {
			t.Errorf("subdirectory created in the collections directory: %s", e.Name())
		}
	}
}

// TestImportAvoidsBuiltinName: an imported file named after a built-in must
// land under a suffixed name, since Get/List would return the built-in instead.
func TestImportAvoidsBuiltinName(t *testing.T) {
	m := newTestManager(t)
	builtin := m.builtins[0].Name
	src := filepath.Join(t.TempDir(), builtin+".txt")
	if err := m.writeFile(src, testEntries()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{builtin + "_2", builtin + "_3"} {
		col, err := m.Import(src)
		if err != nil {
			t.Fatalf("Import: %v", err)
		}
		if col.Name != want {
			t.Errorf("imported as %q, want %q", col.Name, want)
		}
		got, ok := m.Get(col.Name)
		if !ok || got.BuiltIn || len(got.Entries) != len(testEntries()) {
			t.Errorf("Get(%q) = %+v, %v; want the imported colors", col.Name, got, ok)
		}
	}
}
