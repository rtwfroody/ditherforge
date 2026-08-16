package pipeline

import (
	"strings"
	"testing"
)

// warnCapture is a Tracker that records only Warn calls, so the option-level
// warnings RunCached emits can be asserted without a full pipeline run.
type warnCapture struct {
	warns []string
}

func (w *warnCapture) StageStart(string, bool, int) {}
func (w *warnCapture) StageProgress(string, int)    {}
func (w *warnCapture) StageDone(string)             {}
func (w *warnCapture) Warn(kind, message string)    { w.warns = append(w.warns, message) }

// TestBuildPaletteConfigInventoryUnavailable pins the two empty-inventory
// states apart. "No inventory requested" keeps the built-in default color set
// for the free slots; "named a collection this machine doesn't have" must NOT
// substitute it — those are filaments the user doesn't own, and the exported
// 3MF would print with the wrong assignments while looking healthy.
func TestBuildPaletteConfigInventoryUnavailable(t *testing.T) {
	base := Options{NumColors: 4, LockedColors: []string{"#000000", "#FFFFFF"}}

	pcfg, err := buildPaletteConfig(base)
	if err != nil {
		t.Fatalf("buildPaletteConfig (no inventory requested): %v", err)
	}
	if len(pcfg.Inventory) == 0 {
		t.Error("no inventory requested: expected the built-in default color set, got an empty inventory")
	}

	unavailable := base
	unavailable.InventoryUnavailable = true
	unavailable.InventoryCollection = "GoneCollection"
	pcfg, err = buildPaletteConfig(unavailable)
	if err != nil {
		t.Fatalf("buildPaletteConfig (unavailable inventory): %v", err)
	}
	if len(pcfg.Inventory) != 0 {
		t.Errorf("unavailable inventory: got %d substituted inventory entries, want 0 — "+
			"free slots must stay unfilled rather than draw on built-in filaments", len(pcfg.Inventory))
	}
	if len(pcfg.Locked) != 2 {
		t.Errorf("unavailable inventory: locked colors = %d, want 2", len(pcfg.Locked))
	}

	// An explicitly-supplied inventory still wins: the flag only governs the
	// fallback, it does not suppress a real inventory.
	withColors := unavailable
	withColors.InventoryColors = [][3]uint8{{1, 2, 3}, {4, 5, 6}}
	pcfg, err = buildPaletteConfig(withColors)
	if err != nil {
		t.Fatalf("buildPaletteConfig (unavailable + explicit colors): %v", err)
	}
	if len(pcfg.Inventory) != 2 {
		t.Errorf("explicit InventoryColors with the flag set: got %d entries, want 2", len(pcfg.Inventory))
	}
}

// TestPaletteStageKeyDependsOnInventoryUnavailable guards cache coherency:
// both states carry empty Inventory* slices, so without hashing the flag the
// default-set palette would be served for a locked-only run and vice versa.
func TestPaletteStageKeyDependsOnInventoryUnavailable(t *testing.T) {
	c := NewStageCache()
	none := Options{Input: "model.glb", NumColors: 4, Dither: "none"}
	missing := none
	missing.InventoryUnavailable = true

	if c.stageFnv(StagePalette, none) == c.stageFnv(StagePalette, missing) {
		t.Error("StagePalette key did not change when the inventory collection became unavailable; " +
			"the built-in default palette would be served for a locked-only run")
	}
}

// TestWarnUnavailableInventory checks the user-visible notice: silent on a
// healthy run, fired (naming the collection) when the settings named one we
// can't resolve, and silent again when another inventory source took over.
func TestWarnUnavailableInventory(t *testing.T) {
	var w warnCapture
	warnUnavailableInventory(&w, Options{NumColors: 4})
	if len(w.warns) != 0 {
		t.Errorf("healthy run warned: %v", w.warns)
	}

	w = warnCapture{}
	warnUnavailableInventory(&w, Options{
		NumColors:            4,
		InventoryUnavailable: true,
		InventoryCollection:  "GoneCollection",
	})
	if len(w.warns) != 1 {
		t.Fatalf("unavailable inventory: got %d warnings, want 1 (%v)", len(w.warns), w.warns)
	}
	if !strings.Contains(w.warns[0], "GoneCollection") {
		t.Errorf("warning does not name the missing collection: %q", w.warns[0])
	}

	w = warnCapture{}
	warnUnavailableInventory(&w, Options{
		NumColors:            4,
		InventoryUnavailable: true,
		InventoryCollection:  "GoneCollection",
		InventoryColors:      [][3]uint8{{1, 2, 3}},
	})
	if len(w.warns) != 0 {
		t.Errorf("an explicit inventory still warned: %v", w.warns)
	}
}

// TestWarnOffGridLayerHeight covers the layer-height substitution notice. The
// Snapmaker U1's 0.6 nozzle ships 0.20/0.30/0.40 process profiles, so 0.15 is
// off-grid: the exported profile slices at 0.20 while the geometry is built at
// 0.15. An unknown printer resolves nothing to substitute and must stay quiet
// (there is no closest layer height to report).
func TestWarnOffGridLayerHeight(t *testing.T) {
	var w warnCapture
	warnOffGridLayerHeight(&w, Options{NozzleDiameter: 0.6, LayerHeight: 0.2})
	if len(w.warns) != 0 {
		t.Errorf("on-grid layer height warned: %v", w.warns)
	}

	w = warnCapture{}
	warnOffGridLayerHeight(&w, Options{NozzleDiameter: 0.6, LayerHeight: 0.15})
	if len(w.warns) != 1 {
		t.Fatalf("off-grid layer height: got %d warnings, want 1 (%v)", len(w.warns), w.warns)
	}
	if !strings.Contains(w.warns[0], "0.150") || !strings.Contains(w.warns[0], "0.200") {
		t.Errorf("warning must state both the requested and the substituted layer height: %q", w.warns[0])
	}

	w = warnCapture{}
	warnOffGridLayerHeight(&w, Options{Printer: "no_such_printer", NozzleDiameter: 0.6, LayerHeight: 0.15})
	if len(w.warns) != 0 {
		t.Errorf("unknown printer warned without a substitute profile to report: %v", w.warns)
	}
}
