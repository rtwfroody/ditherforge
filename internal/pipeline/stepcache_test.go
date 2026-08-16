package pipeline

import (
	"encoding/binary"
	"hash/fnv"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestMaterialXSamplerMemoizedByFileStamp verifies the cache keyed
// by (path, mtime, size). Constant-base-color samplers are value-typed
// so we observe behavior via the sampled color, not pointer identity:
// rewriting the file with a different constant must change the
// reported color, while two calls without a rewrite must not.
func TestMaterialXSamplerMemoizedByFileStamp(t *testing.T) {
	c := NewStageCache()

	// Empty path → (nil, nil) every time.
	if s, err := c.materialXSampler(""); s != nil || err != nil {
		t.Errorf("empty path: got (%v, %v), want (nil, nil)", s, err)
	}

	mtlx := func(hex string) string {
		return `<?xml version="1.0"?>
<materialx version="1.39">
  <standard_surface name="ss" type="surfaceshader">
    <input name="base_color" type="color3" value="` + hex + `"/>
  </standard_surface>
  <surfacematerial name="m" type="material">
    <input name="surfaceshader" type="surfaceshader" nodename="ss"/>
  </surfacematerial>
</materialx>`
	}
	p := writeMtlxTempFile(t, mtlx("0.5, 0.5, 0.5"))
	s1, err := c.materialXSampler(p)
	if err != nil {
		t.Fatalf("first call: %v", err)
	}
	if got := s1.Sample([3]float64{}); got != [3]float64{0.5, 0.5, 0.5} {
		t.Fatalf("first sample: got %v, want (0.5, 0.5, 0.5)", got)
	}

	// Same file, second call: cache hit, same color.
	s2, err := c.materialXSampler(p)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if got := s2.Sample([3]float64{}); got != [3]float64{0.5, 0.5, 0.5} {
		t.Errorf("cache hit but color drifted: got %v, want (0.5, 0.5, 0.5)", got)
	}

	// Rewrite with a different constant + bump mtime → cache miss →
	// new sampler reflects the new color.
	if err := os.WriteFile(p, []byte(mtlx("0.1, 0.2, 0.3")), 0644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(p, future, future)
	s3, err := c.materialXSampler(p)
	if err != nil {
		t.Fatalf("post-edit call: %v", err)
	}
	if got := s3.Sample([3]float64{}); got != [3]float64{0.1, 0.2, 0.3} {
		t.Errorf("post-edit color: got %v, want (0.1, 0.2, 0.3) — cache key ignored an mtime change", got)
	}

	// Parse error caching: malformed file → error both calls.
	bad := writeMtlxTempFile(t, `<not valid mtlx>`)
	if _, err := c.materialXSampler(bad); err == nil {
		t.Fatalf("malformed mtlx: expected error, got nil")
	}
	if _, err := c.materialXSampler(bad); err == nil {
		t.Fatalf("second call on malformed mtlx: expected cached error, got nil")
	}
}

// TestWriteFileStampBoundaries pins the stamp helper's three cases apart:
// an empty path (nothing configured) keeps the historical (0, 0) bytes, an
// unstat-able path writes a sentinel instead of nothing, and a readable file
// stamps its own mtime/size. If the unreadable case aliased either of the
// others, a stat-failing run would serve blobs built from a different file.
func TestWriteFileStampBoundaries(t *testing.T) {
	stamp := func(path string) uint64 {
		h := fnv.New64a()
		writeFileStamp(h, path)
		return h.Sum64()
	}
	empty := stamp("")
	missing := stamp("/no/such/path.mtlx")
	readable := stamp(writeMtlxTempFile(t, "<materialx version=\"1.39\"/>"))

	if empty == missing {
		t.Error("empty path and unstat-able path hashed identically; " +
			"a stat failure would alias the no-file-configured key")
	}
	if readable == missing || readable == empty {
		t.Error("a readable file hashed identically to a missing/empty path")
	}

	// The empty-path bytes are a cache-compat contract: existing MaterialX
	// keys (the overwhelmingly common no-.mtlx case) must not shift.
	h := fnv.New64a()
	binary.Write(h, binary.LittleEndian, int64(0))
	binary.Write(h, binary.LittleEndian, int64(0))
	if empty != h.Sum64() {
		t.Error("empty-path stamp is no longer the historical (0, 0) int64 pair; " +
			"every voxelize/sticker cache entry without a MaterialX file just went stale")
	}
}

// TestStickerStageKeyDependsOnImageSize covers the timestamp-preserving
// replacement (cp -p, rsync -a, a restored backup): the sticker PNG's bytes
// change but its mtime doesn't, so an mtime-only stamp would serve decal
// geometry and texels built from the old image.
func TestStickerStageKeyDependsOnImageSize(t *testing.T) {
	c := NewStageCache()
	img := filepath.Join(t.TempDir(), "sticker.png")
	if err := os.WriteFile(img, []byte("small"), 0644); err != nil {
		t.Fatalf("write sticker: %v", err)
	}
	stamped := time.Now().Add(-time.Hour)
	if err := os.Chtimes(img, stamped, stamped); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	opts := Options{
		Input: "model.glb",
		Stickers: []Sticker{
			{ImagePath: img, Mode: "unfold", Scale: 1, MaxAngle: 90},
		},
	}
	before := c.stageFnv(StageSticker, opts)

	// Replace the contents, restoring the original mtime exactly.
	if err := os.WriteFile(img, []byte("a considerably longer image"), 0644); err != nil {
		t.Fatalf("rewrite sticker: %v", err)
	}
	if err := os.Chtimes(img, stamped, stamped); err != nil {
		t.Fatalf("restore mtime: %v", err)
	}
	if c.stageFnv(StageSticker, opts) == before {
		t.Error("StageSticker key survived a same-mtime sticker image replacement; " +
			"stale decal geometry would be served from cache")
	}

	// An unreadable image must not hash like any readable one either.
	if err := os.Remove(img); err != nil {
		t.Fatalf("remove sticker: %v", err)
	}
	if c.stageFnv(StageSticker, opts) == before {
		t.Error("StageSticker key for a missing sticker image collided with a readable one")
	}
}

// TestPaletteStageKeyDependsOnDithering guards the selection objective:
// runPalette hands voxel.ResolvePalette dithering = (Dither != "none"), which
// picks between two different searches. Dither's StageID is higher than
// Palette's, so the cumulative cascade can't cover it — the palette key must
// carry the flag itself. Switching between two real dither modes leaves the
// objective (and so the key) alone.
func TestPaletteStageKeyDependsOnDithering(t *testing.T) {
	c := NewStageCache()
	none := Options{Input: "model.glb", NumColors: 4, Dither: "none"}
	fs := none
	fs.Dither = "fs"
	riemersma := none
	riemersma.Dither = "riemersma"

	if c.stageFnv(StagePalette, none) == c.stageFnv(StagePalette, fs) {
		t.Error("StagePalette key did not change between dither=none and dither=fs; " +
			"the palette selected for one objective would be served for the other")
	}
	if c.stageFnv(StagePalette, fs) != c.stageFnv(StagePalette, riemersma) {
		t.Error("StagePalette key changed between two real dither modes; " +
			"the selection objective is identical, so the palette must not rebuild")
	}
}

// writeMtlxTempFile drops a tiny .mtlx file into a freshly-created
// temp dir and returns its path. Test helper for the MaterialX cache
// tests below — the contents don't have to be a valid graph since
// settingsForStage only stat()s the file.
func writeMtlxTempFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "graph.mtlx")
	if err := os.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatalf("write mtlx: %v", err)
	}
	return p
}

// TestStickerStageKeyDependsOnBaseColor guards a cache-coherency contract:
// the Sticker stage body deep-clones lo.ColorModel into so.Model, including
// FaceBaseColor. The per-run applyBaseColor reapplies the override to
// lo.ColorModel but not to so.Model. So a base-color change must invalidate
// the sticker stage; otherwise voxelize samples colors from a stale
// so.Model.FaceBaseColor.
func TestStickerStageKeyDependsOnBaseColor(t *testing.T) {
	c := NewStageCache()
	base := Options{
		Input:     "model.glb",
		BaseColor: "#FF0000",
		Stickers: []Sticker{
			{ImagePath: "sticker.png", Mode: "unfold", Scale: 1, MaxAngle: 90},
		},
	}
	changed := base
	changed.BaseColor = "#00FF00"

	if c.stageFnv(StageSticker, base) == c.stageFnv(StageSticker, changed) {
		t.Fatal("StageSticker key did not change when BaseColor changed; " +
			"the Sticker stage body's so.Model.FaceBaseColor would be stale on a cached run")
	}
}

// TestLoadStageKeyIndependentOfBaseColor protects the design intent
// stated in voxelizeSettings's doc comment: the load cache survives
// base-color changes because applyBaseColor patches the cached
// ColorModel in place.
func TestLoadStageKeyIndependentOfBaseColor(t *testing.T) {
	c := NewStageCache()
	base := Options{Input: "model.glb", BaseColor: "#FF0000"}
	changed := base
	changed.BaseColor = "#00FF00"

	if c.stageFnv(StageLoad, base) != c.stageFnv(StageLoad, changed) {
		t.Error("StageLoad key changed on BaseColor change; load cache should survive")
	}
}

// TestVoxelizeStageKeyDependsOnBaseColor is a sanity check that the existing
// voxelize invalidation rule still holds.
func TestVoxelizeStageKeyDependsOnBaseColor(t *testing.T) {
	c := NewStageCache()
	base := Options{Input: "model.glb", BaseColor: "#FF0000"}
	changed := base
	changed.BaseColor = "#00FF00"

	if c.stageFnv(StageVoxelize, base) == c.stageFnv(StageVoxelize, changed) {
		t.Fatal("StageVoxelize key did not change when BaseColor changed")
	}
}

// TestVoxelizeStageKeyDependsOnMaterialX guards the same invalidation
// contract for the MaterialX base-color override: changing the path,
// the file's bytes (via mtime/size), the tile size, or the triplanar
// sharpness must each independently invalidate the voxelize cache
// because the per-voxel sampler reads them.
func TestVoxelizeStageKeyDependsOnMaterialX(t *testing.T) {
	c := NewStageCache()
	mtlxA := writeMtlxTempFile(t, "<materialx version=\"1.39\"/>")
	mtlxB := writeMtlxTempFile(t, "<materialx version=\"1.39\"><nodegraph/></materialx>")
	base := Options{
		Input:                                "model.glb",
		BaseColorMaterialX:                   mtlxA,
		BaseColorMaterialXTileMM:             10,
		BaseColorMaterialXTriplanarSharpness: 4,
	}
	pathChanged := base
	pathChanged.BaseColorMaterialX = mtlxB
	tileChanged := base
	tileChanged.BaseColorMaterialXTileMM = 20
	sharpChanged := base
	sharpChanged.BaseColorMaterialXTriplanarSharpness = 8

	if c.stageFnv(StageVoxelize, base) == c.stageFnv(StageVoxelize, pathChanged) {
		t.Error("StageVoxelize key did not change when BaseColorMaterialX path changed")
	}
	if c.stageFnv(StageVoxelize, base) == c.stageFnv(StageVoxelize, tileChanged) {
		t.Error("StageVoxelize key did not change when BaseColorMaterialXTileMM changed")
	}
	if c.stageFnv(StageVoxelize, base) == c.stageFnv(StageVoxelize, sharpChanged) {
		t.Error("StageVoxelize key did not change when BaseColorMaterialXTriplanarSharpness changed")
	}

	// Edit-in-place: same path, larger file. Different size must
	// invalidate even though the path string is unchanged.
	beforeEdit := c.stageFnv(StageVoxelize, base)
	if err := os.WriteFile(mtlxA, []byte("<materialx version=\"1.39\"><x/></materialx>"), 0644); err != nil {
		t.Fatalf("rewrite mtlx: %v", err)
	}
	// Bump mtime forward a hair to defeat filesystems that only stamp
	// at second granularity.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(mtlxA, future, future)
	afterEdit := c.stageFnv(StageVoxelize, base)
	if beforeEdit == afterEdit {
		t.Error("StageVoxelize key did not change after rewriting the .mtlx file (mtime/size hash broken)")
	}
}

// TestStickerStageKeyDependsOnMaterialX is the sticker-stage analogue
// of TestStickerStageKeyDependsOnBaseColor for the MaterialX override.
// the Sticker stage body deep-clones lo.ColorModel into so.Model with whatever
// pattern was baked into FaceBaseColor by the per-face preview bake;
// any change to the underlying .mtlx must invalidate that cached
// clone.
func TestStickerStageKeyDependsOnMaterialX(t *testing.T) {
	c := NewStageCache()
	mtlxA := writeMtlxTempFile(t, "<materialx version=\"1.39\"/>")
	mtlxB := writeMtlxTempFile(t, "<materialx version=\"1.39\"><nodegraph/></materialx>")
	base := Options{
		Input:                                "model.glb",
		BaseColorMaterialX:                   mtlxA,
		BaseColorMaterialXTileMM:             10,
		BaseColorMaterialXTriplanarSharpness: 4,
		Stickers: []Sticker{
			{ImagePath: "sticker.png", Mode: "unfold", Scale: 1, MaxAngle: 90},
		},
	}
	pathChanged := base
	pathChanged.BaseColorMaterialX = mtlxB
	tileChanged := base
	tileChanged.BaseColorMaterialXTileMM = 20
	sharpChanged := base
	sharpChanged.BaseColorMaterialXTriplanarSharpness = 8

	if c.stageFnv(StageSticker, base) == c.stageFnv(StageSticker, pathChanged) {
		t.Error("StageSticker key did not change when BaseColorMaterialX path changed; " +
			"the Sticker stage body's so.Model.FaceBaseColor would be stale on a cached run")
	}
	if c.stageFnv(StageSticker, base) == c.stageFnv(StageSticker, tileChanged) {
		t.Error("StageSticker key did not change when BaseColorMaterialXTileMM changed")
	}
	if c.stageFnv(StageSticker, base) == c.stageFnv(StageSticker, sharpChanged) {
		t.Error("StageSticker key did not change when BaseColorMaterialXTriplanarSharpness changed")
	}
}

// TestLoadStageKeyIndependentOfMaterialX mirrors the design intent that
// the per-run applyBaseColor patches caches in place — load must survive
// .mtlx changes the same way it survives hex changes.
func TestLoadStageKeyIndependentOfMaterialX(t *testing.T) {
	c := NewStageCache()
	mtlxA := writeMtlxTempFile(t, "<materialx version=\"1.39\"/>")
	mtlxB := writeMtlxTempFile(t, "<materialx version=\"1.39\"><nodegraph/></materialx>")
	base := Options{
		Input:                                "model.glb",
		BaseColorMaterialX:                   mtlxA,
		BaseColorMaterialXTileMM:             10,
		BaseColorMaterialXTriplanarSharpness: 4,
	}
	changed := base
	changed.BaseColorMaterialX = mtlxB
	changed.BaseColorMaterialXTileMM = 20
	changed.BaseColorMaterialXTriplanarSharpness = 8

	if c.stageFnv(StageLoad, base) != c.stageFnv(StageLoad, changed) {
		t.Error("StageLoad key changed on MaterialX change; load cache should survive")
	}
}

// TestVoxelizeStageKeyDependsOnResolvedCellSizes pins the contract that
// the voxelize cache key tracks the resolved voxel cell sizes — not
// the inputs that feed voxelCellSizes. Switching printer between two
// registry profiles with different line widths (snapmaker_u1's 0.42 vs
// prusa_xl's 0.45 at 0.4mm / 0.20mm) must invalidate even though
// NozzleDiameter and LayerHeight are equal. NozzleDiameter and
// LayerHeight changes also still invalidate via the same resolved-size
// path.
func TestVoxelizeStageKeyDependsOnResolvedCellSizes(t *testing.T) {
	c := NewStageCache()
	base := Options{
		Input:          "model.glb",
		Printer:        "snapmaker_u1",
		NozzleDiameter: 0.4,
		LayerHeight:    0.20,
	}
	printerSwap := base
	printerSwap.Printer = "prusa_xl"
	// Precondition: the test relies on the two profiles resolving to
	// different cell sizes (0.42 vs 0.45 line width on 0.4mm/0.20mm).
	// If upstream OrcaSlicer ships profile updates that converge the
	// two, fail here loudly rather than letting the contract assertion
	// below silently pass for the wrong reason.
	baseCells := voxelCellSizes(base)
	swapCells := voxelCellSizes(printerSwap)
	if baseCells == swapCells {
		t.Fatalf("test precondition broken: snapmaker_u1 and prusa_xl now resolve to identical cell sizes %+v — pick a different profile pair", baseCells)
	}
	if c.stageFnv(StageVoxelize, base) == c.stageFnv(StageVoxelize, printerSwap) {
		t.Error("StageVoxelize key did not change when Printer swap altered the resolved line width")
	}
	nozzleChange := base
	nozzleChange.NozzleDiameter = 0.6
	if c.stageFnv(StageVoxelize, base) == c.stageFnv(StageVoxelize, nozzleChange) {
		t.Error("StageVoxelize key did not change when NozzleDiameter changed the resolved cell sizes")
	}
	layerChange := base
	layerChange.LayerHeight = 0.30
	if c.stageFnv(StageVoxelize, base) == c.stageFnv(StageVoxelize, layerChange) {
		t.Error("StageVoxelize key did not change when LayerHeight changed the resolved cell sizes")
	}
}
