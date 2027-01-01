package pipeline

import (
	"encoding/binary"
	"fmt"
	"hash"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/rtwfroody/ditherforge/internal/cacheblob"
	"github.com/rtwfroody/ditherforge/internal/cellslicer"
	"github.com/rtwfroody/ditherforge/internal/diskcache"
	"github.com/rtwfroody/ditherforge/internal/loader"
	"github.com/rtwfroody/ditherforge/internal/materialx"
	"github.com/rtwfroody/ditherforge/internal/palette"
	"github.com/rtwfroody/ditherforge/internal/plog"
	"github.com/rtwfroody/ditherforge/internal/progress"
	"github.com/rtwfroody/ditherforge/internal/split"
	"github.com/rtwfroody/ditherforge/internal/voxel"
)

// StageID identifies a pipeline stage.
type StageID int

const (
	// StageParse parses the input file into a pristine *LoadedModel in
	// file units, with no transformations applied. Output is small and
	// only depends on (Input, ObjectIndex). Replaced what used
	// to be a separate "raw cache" living outside the stages array.
	StageParse StageID = iota
	// StagePreload is the cheap half of loading: it clones, unit-scales,
	// Z-normalizes the parsed model and builds the input preview
	// MeshData. Split out from StageLoad so the GUI can show the input
	// model the instant it's loaded — before the slow decimate/alpha-wrap
	// work in StageLoad ("Preparing geometry").
	StagePreload
	// StageLoad is the heavy half of loading: it decimates the
	// already-scaled StagePreload mesh and, when enabled, alpha-wraps it.
	// Alpha-wrap (the slow part) is folded into this stage's body, not a
	// separate stage — so the on-disk cache for StageLoad subsumes what
	// used to be a separate alpha-wrap cache.
	StageLoad
	// StageSplit cuts the watertight loaded mesh in two and lays the
	// halves out side-by-side on the bed (see docs/SPLIT.md). The
	// Voxelize and downstream stages consume the split output when
	// Options.Split.Enabled is true. When disabled, the stage is a
	// passthrough.
	StageSplit
	StageSticker // builds decals from mesh, before voxelization
	StageVoxelize
	StagePalette
	StageDither
	StageClip
	StageMerge
	numStages
)

// stageSubdir returns the on-disk subdirectory for a stage. Used as the
// "stage" argument to diskcache.Cache.{Get,Set}.
func stageSubdir(s StageID) string {
	return stageDefs[s].Subdir
}

// stageDescription returns a short human-readable summary of what an
// entry for (stage, opts) contains. Stored in the disk-cache meta
// sidecar and printed during sweeps so the operator can see what's
// being evicted ("Load: foo.glb (alpha-wrap)" beats an opaque hash).
func stageDescription(stage StageID, opts Options) string {
	return stageDefs[stage].Description(opts)
}

// Per-stage description builders, referenced by the stageDefs table.

func describeParse(opts Options) string {
	return fmt.Sprintf("Parse: %s", filepath.Base(opts.Input))
}

func describePreload(opts Options) string {
	return fmt.Sprintf("Preload: %s", filepath.Base(opts.Input))
}

func describeLoad(opts Options) string {
	s := fmt.Sprintf("Load: %s", filepath.Base(opts.Input))
	switch opts.MeshRepair {
	case RepairAlphaWrap:
		s += " (alpha-wrap)"
	case RepairFWN:
		s += " (fwn repair)"
	}
	return s
}

func describeSplit(opts Options) string {
	base := filepath.Base(opts.Input)
	if !opts.Split.Enabled {
		return fmt.Sprintf("Split: %s (off)", base)
	}
	axisName := []string{"X", "Y", "Z"}[opts.Split.Axis]
	countStr := fmt.Sprintf("×%d", opts.Split.ConnectorCount)
	if opts.Split.ConnectorCount == 0 {
		countStr = "×auto"
	}
	tiltStr := ""
	if opts.Split.TiltADeg != 0 || opts.Split.TiltBDeg != 0 {
		tiltStr = fmt.Sprintf(", tilt %.0f°/%.0f°", opts.Split.TiltADeg, opts.Split.TiltBDeg)
	}
	return fmt.Sprintf("Split: %s (%s@%.1fmm%s, %s %s)",
		base, axisName, opts.Split.Offset, tiltStr, opts.Split.ConnectorStyle, countStr)
}

func describeSticker(opts Options) string {
	return fmt.Sprintf("Stickers: %s (%d)", filepath.Base(opts.Input), len(opts.Stickers))
}

func describeVoxelize(opts Options) string {
	return fmt.Sprintf("Voxelize: %s @ %.2f/%.2fmm", filepath.Base(opts.Input), opts.NozzleDiameter, opts.LayerHeight)
}

func describePalette(opts Options) string {
	return fmt.Sprintf("Palette: %s (%d colors)", filepath.Base(opts.Input), opts.NumColors)
}

func describeDither(opts Options) string {
	mode := opts.Dither
	if mode == "" {
		mode = "default"
	}
	return fmt.Sprintf("Dither: %s (%s)", filepath.Base(opts.Input), mode)
}

func describeClip(opts Options) string {
	return fmt.Sprintf("Clip: %s", filepath.Base(opts.Input))
}

func describeMerge(opts Options) string {
	return fmt.Sprintf("Merge: %s", filepath.Base(opts.Input))
}

// StageCache holds per-stage cached outputs as compressed cacheblob
// bytes on disk. There is no separate in-memory tier of compressed
// blobs: the OS page cache keeps recent reads resident and decode
// (zstd + gob) dominates hit latency anyway, so a process-local copy
// of the same compressed bytes earns very little. Within a single
// pipeline invocation, pipelineRun (run.go) memoizes the live decoded
// struct so a stage is decoded at most once per run.
type StageCache struct {
	// disk persists cacheblobs across app restarts. nil = caching
	// disabled (everything recomputes; tests use this).
	disk *diskcache.Cache

	// diskWrites tracks async disk-write goroutines so the app can wait
	// for them at shutdown. Without this, the OS kills mid-flight writes
	// (which take seconds for big payloads like a 400 MB load entry),
	// leaving the cache incomplete and the next session re-doing work
	// that should have hit the cache.
	diskWrites sync.WaitGroup

	// memoMu guards every lazily-memoized field below (inputHash*,
	// invContents*, mtlxSampler*, mtlxWarnedPath). Stage keys are NOT
	// computed only on the pipeline worker: the Wails debug readers
	// (SelectCellDiagnostics, DebugCellsSlabSVG, SplitPreview) query the
	// cache without taking the app mutex, so they derive keys on a second
	// goroutine while a run is in flight. Besides being a data race, a
	// torn update (inputHashPath advanced while inputHash still holds the
	// previous digest) would key blobs against the wrong file.
	//
	// Held only across one memo's check-recompute-store, never across a
	// blob encode/decode. The recompute can take a while on a changed
	// file: it hashes the whole input model, or parses and decodes a whole
	// MaterialX package. None of the memoized helpers calls another, so one
	// non-reentrant mutex covers them all.
	memoMu sync.Mutex

	// inputHash caches sha256 of the current input file's contents so we
	// don't re-hash on every key derivation within a session. Tracked by
	// (path, mtime, size); a change to any forces a re-hash.
	inputHashPath  string
	inputHashMtime time.Time
	inputHashSize  int64
	inputHash      string

	// invContents caches the inventory file's contents (used in
	// paletteSettings) so stageFnv doesn't re-read the file on every
	// cache lookup. Tracked by (path, mtime, size) like inputHash.
	invContentsPath  string
	invContentsMtime time.Time
	invContentsSize  int64
	invContents      string

	// mtlxSampler caches the parsed-and-compiled MaterialX sampler so
	// applyBaseColor (preview bake) and the voxelize stage (per-voxel
	// sample) share one parse + image-decode per pipeline run.
	// Errors are cached too — a malformed .mtlx shouldn't be re-tried
	// on every consumer call within a session. Tracked by (path,
	// mtime, size) like inputHash/invContents.
	mtlxSamplerPath  string
	mtlxSamplerMtime time.Time
	mtlxSamplerSize  int64
	mtlxSampler      materialx.Sampler
	mtlxSamplerErr   error
	// mtlxWarnedPath suppresses duplicate "ignoring MaterialX base
	// color" warnings: applyBaseColor and the Voxelize stage both
	// build the override per run, and a malformed .mtlx would
	// otherwise fire the same toast twice. Cleared whenever a
	// different path is consulted. Guarded by memoMu; use
	// claimMaterialXWarn / clearMaterialXWarn rather than touching it
	// directly, so tracker.Warn stays outside the lock.
	mtlxWarnedPath string
}

// claimMaterialXWarn reports whether the caller owns the "ignoring
// MaterialX base color" warning for path — true exactly once per
// (session, path) until clearMaterialXWarn resets it.
func (c *StageCache) claimMaterialXWarn(path string) bool {
	c.memoMu.Lock()
	defer c.memoMu.Unlock()
	if c.mtlxWarnedPath == path {
		return false
	}
	c.mtlxWarnedPath = path
	return true
}

// clearMaterialXWarn re-arms the warning dedup so a later failure on a
// path that currently resolves cleanly warns again.
func (c *StageCache) clearMaterialXWarn() {
	c.memoMu.Lock()
	defer c.memoMu.Unlock()
	c.mtlxWarnedPath = ""
}

// NewStageCache returns an empty stage cache with no disk persistence.
// Use SetDisk to attach a disk tier.
func NewStageCache() *StageCache {
	return &StageCache{}
}

// SetDisk attaches a disk cache. Call this once after NewStageCache; passing
// nil keeps persistence disabled.
func (c *StageCache) SetDisk(d *diskcache.Cache) {
	c.disk = d
}

// runStageCached is the canonical wrapper every pipeline stage uses. It:
//
//   - on a cache hit, returns the freshly-decoded value (cached != nil)
//     so the caller can stash it directly without a second cache read;
//   - on a miss, times the body, lets body emit its own progress markers
//     (some stages are spinners, some have determinate progress bars from
//     inner functions like DecimateMesh / VoxelizeTwoGrids), and on
//     success calls stampCost to back-fill the disk meta sidecar with
//     the wall-clock generation time.
//
// Returning the decoded value (rather than letting the caller re-fetch
// it) is load-bearing: the disk cache is swept asynchronously after
// every pipeline run, and a sweep that fires between the cache-hit
// detection here and a second cache.get from the caller would delete
// the file out from under us, leaving the caller with nil. Surfaced
// previously as a SIGSEGV in applyBaseColor when Load returned
// (nil, nil).
//
// body is responsible only for producing and persisting the stage's
// result. In normal use, callers reach this helper via runStage (in
// run.go), which wraps body to memoize the live pointer into
// pipelineRun and queue the async cache.set. After body returns
// successfully, runStageCached calls stampCost to back-fill the
// disk-side meta sidecar with description and wall-clock duration.
//
// Direct callers are rare; prefer runStage.
func runStageCached(
	cache *StageCache,
	stage StageID,
	opts Options,
	tracker progress.Tracker,
	body func() error,
) (cached any, err error) {
	name := stageNames[stage]
	key := cache.stageKey(stage, opts)
	getStart := time.Now()
	// Probe existence first (cheap stat) so the GUI shows the stage as a
	// running cache load during the blob read + decode, which can take
	// seconds for big stages. On a miss nothing is emitted here — the
	// stage body begins its own markers after its deps resolve.
	var st *progress.Stage
	if cache.has(stage, opts) {
		st = progress.BeginStageCached(tracker, name)
	}
	v, src := cache.getWithSource(stage, opts)
	if v != nil {
		plog.Printf("%s: cache hit (%s, %s) key=%s", name,
			hitSourceLabel(src), time.Since(getStart).Round(time.Microsecond),
			shortKey(key))
		if st == nil {
			st = progress.BeginStageCached(tracker, name)
		}
		st.Done()
		return v, nil
	}
	// Probe said yes but the get missed (sweep raced us, or a corrupt
	// blob was deleted by getWithSource). Close the row; the body will
	// restart the stage's markers and the frontend reuses the row.
	st.Done()
	plog.Printf("%s: starting (cache miss key=%s)", name, shortKey(key))
	start := time.Now()
	// Panic containment: a panicking stage body becomes a stage error
	// instead of a crashed app. The stack is preserved in the error so
	// the GUI's error banner (and the log) still point at the bug.
	// Worker-goroutine panics inside the stage are converted to errors
	// at their own pools (runParallel, runClipJobs) and arrive here as
	// ordinary body errors.
	runBody := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%s: panic: %v\n%s", name, r, debug.Stack())
			}
		}()
		return body()
	}
	if err := runBody(); err != nil {
		// Errored runs don't record cost. The body may not have
		// written its result (or wrote a partial), so a meta
		// pointing at it would be misleading.
		plog.Printf("%s: failed after %s — %v", name,
			time.Since(start).Round(time.Millisecond), err)
		return nil, err
	}
	plog.Printf("%s: done in %s", name,
		time.Since(start).Round(time.Millisecond))
	// Body wrote the blob via the typed setter. Stamp the disk
	// meta sidecar with description and wall-clock cost so the
	// next sweep can rank this entry correctly.
	cache.stampCost(stage, opts, time.Since(start))
	return nil, nil
}

// shortKey returns the first 12 hex chars of a stage cache key — enough
// to disambiguate runs in console logs without dumping the full SHA. An
// empty key (input file unhashable) renders as "?".
func shortKey(key string) string {
	if key == "" {
		return "?"
	}
	if len(key) > 12 {
		return key[:12]
	}
	return key
}

// hitSourceLabel returns a short label for console messages.
func hitSourceLabel(s hitSource) string {
	if s == hitDisk {
		return "disk"
	}
	return "miss"
}

// WaitForDiskWrites blocks until all in-flight async disk writes have
// completed. Call from shutdown so a 400 MB compressed load entry
// doesn't get its goroutine killed mid-flight by process exit.
func (c *StageCache) WaitForDiskWrites() {
	c.diskWrites.Wait()
}

// Disk returns the attached disk cache, or nil if persistence is disabled.
func (c *StageCache) Disk() *diskcache.Cache {
	return c.disk
}

// inventoryContents returns the inventory file's contents, memoized within
// the session by (path, mtime, size). Returns "" if the file can't be read.
// Used by stageFnv for paletteSettings, which is called many times per run.
//
// Safe to call from any goroutine: the memo is guarded by memoMu (the
// stat happens outside the lock; only the check-recompute-store is
// serialized).
func (c *StageCache) inventoryContents(path string) string {
	if path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	c.memoMu.Lock()
	defer c.memoMu.Unlock()
	if c.invContentsPath == path &&
		c.invContentsMtime.Equal(info.ModTime()) && c.invContentsSize == info.Size() {
		return c.invContents
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	c.invContents = string(data)
	c.invContentsPath = path
	c.invContentsMtime = info.ModTime()
	c.invContentsSize = info.Size()
	return c.invContents
}

// inputContentHash returns a sha256 of opts.Input's contents, memoized within
// the session by (path, mtime, size). Returns "" on stat or read failure;
// callers treat that as "no disk caching for this run".
//
// Safe to call from any goroutine: the memo is guarded by memoMu, and the
// (path, mtime, size, digest) tuple is only ever published as a unit, so a
// concurrent key derivation can never see a digest that belongs to a
// different file.
func (c *StageCache) inputContentHash(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	c.memoMu.Lock()
	defer c.memoMu.Unlock()
	if c.inputHash != "" && c.inputHashPath == path &&
		c.inputHashMtime.Equal(info.ModTime()) && c.inputHashSize == info.Size() {
		return c.inputHash
	}
	h, err := diskcache.HashFile(path)
	if err != nil {
		return ""
	}
	c.inputHash = h
	c.inputHashPath = path
	c.inputHashMtime = info.ModTime()
	c.inputHashSize = info.Size()
	return h
}

// stageKey returns the unified cache key for a stage. It's a hex sha256 of
// the version, the input file's content hash, and the FNV hashes of every
// stage's individual settings up through (and including) `stage`. Two key
// properties:
//
//   - Cascade: changing an upstream stage's settings changes every
//     downstream stage's key. No explicit invalidation needed.
//   - Determinism: identical (file content, settings) on a different machine
//     or app restart yields the same key — disk hits work across sessions.
//
// Returns "" if the file can't be hashed; callers must treat that as "no
// caching for this run" and recompute every stage.
func (c *StageCache) stageKey(stage StageID, opts Options) string {
	fh := c.inputContentHash(opts.Input)
	if fh == "" {
		return ""
	}
	parts := make([]string, 0, 3+int(stage)+1)
	parts = append(parts, Version, fh)
	for s := StageID(0); s <= stage; s++ {
		parts = append(parts, fmt.Sprintf("%016x", c.stageFnv(s, opts)))
	}
	return diskcache.Key(parts...)
}

// sizeKeyPart formats opts.Size (*float32) into a stable key string. nil is
// distinct from any concrete value.
func sizeKeyPart(s *float32) string {
	if s == nil {
		return "nil"
	}
	return fmt.Sprintf("%g", *s)
}

// Per-stage output types.

// preloadOutput is StagePreload's result: the scaled, Z-normalized,
// pristine mesh plus the input preview MeshData. It carries everything
// the GUI needs to render the input model immediately, before StageLoad
// runs decimation and alpha-wrap. Plain gob round-trips it (the single
// Model pointer has no aliasing to preserve, unlike loadOutput).
type preloadOutput struct {
	// Model is the scaled+normalized pristine mesh (no decimate/wrap).
	// StageLoad clones this into its editable ColorModel.
	Model        *loader.LoadedModel
	InputMesh    *MeshData
	PreviewScale float32 // scale factor to convert pipeline coords back to preview coords
	ExtentMM     float32 // native max bounding-box extent in mm (scale=1.0, size=unset)
	// ScaledMaxExtentMM is the max bounding-box dimension of the
	// scaled+normalized model in pipeline-mm (i.e. ExtentMM / PreviewScale).
	// It is the canonical denominator used by resolveFractionalOptions to
	// convert the size-relative option fields (a fraction of this) back into
	// absolute pipeline-mm. Captured here, pre-decimate/wrap, so the
	// denominator is stable even though later stages perturb the bbox.
	ScaledMaxExtentMM float32
}

type loadOutput struct {
	// Model is the geometry model used for voxelization, decimation, and
	// clip-shell construction. When alpha-wrap is enabled, Model is the
	// wrapped (cleaned) mesh; otherwise it aliases ColorModel.
	Model *loader.LoadedModel
	// ColorModel is the original loaded mesh, carrying UVs, textures, and
	// materials. Used for color sampling and sticker placement. When
	// alpha-wrap is disabled, Model == ColorModel.
	ColorModel   *loader.LoadedModel
	PreviewScale float32 // scale factor to convert pipeline coords back to preview coords
	ExtentMM     float32 // native max bounding-box extent in mm (scale=1.0, size=unset)
	// BaseColorAtlas is the packed atlas of per-triangle MaterialX
	// bake patches used by the input preview when MaterialX is
	// active. Rebuilt by applyBaseColor (into its copy-on-write
	// replacement) whenever the appliedBaseColor* tuple changes. Nil
	// when no MaterialX override is active, and never persisted.
	BaseColorAtlas *BaseColorAtlas
	// appliedBaseColor / appliedBaseColorMaterialX{,TileMM,TriplanarSharpness}
	// track the base-color override currently baked into
	// ColorModel.FaceBaseColor. The tuple is the cache key for the
	// in-place mutation: when any field diverges from the corresponding
	// opts.* value, applyBaseColor resets from the parse cache and re-bakes.
	// All empty/zero means pristine.
	appliedBaseColor                            string
	appliedBaseColorMaterialX                   string
	appliedBaseColorMaterialXTileMM             float64
	appliedBaseColorMaterialXTriplanarSharpness float64
	// markersValid reports whether the appliedBaseColor* fields above
	// accurately describe what is currently baked into
	// ColorModel.FaceBaseColor. True only for a loadOutput produced fresh
	// by the Load stage body (or by applyBaseColor's copy-on-write bake).
	// It is unexported, so gob drops it on the disk round-trip: a decoded
	// loadOutput always reads markersValid==false.
	//
	// That is the point — the markers cannot be trusted on a decoded blob.
	// Blobs this build writes are pre-bake (applyBaseColor never touches
	// the object handed to cache.set), but blobs left by older builds —
	// which baked in place, racing the encoder — can hold baked colors
	// behind markers that decode to the zero/pristine value. With
	// markersValid false, applyBaseColor refuses to trust the
	// pristine-looking markers and restores FaceBaseColor from the parse
	// cache before reapplying the override.
	markersValid bool
}

type voxelizeOutput struct {
	// Cells holds one ActiveCell per visible cellslicer cell, with
	// the cell's centroid XYZ, sampled Color, and XY area times
	// LayerHeight. Produced by the Voxelize stage from the cellslicer
	// partition (colors already corrected by buildColorCorrect at sample
	// time); consumed by Palette / Dither without their needing to know
	// the cell topology.
	Cells []voxel.ActiveCell

	// CellSlabs is the full slab/cell partition (visible AND hidden
	// cells) needed by the Clip stage to extrude per-cell prisms.
	CellSlabs []cellslicer.Slab
	// CellSamples is one entry per cell across all slabs, parallel
	// to flattening CellSlabs[*].Cells. Carries sampled colors,
	// alpha, and slab index so Clip can color output fragments by
	// dithered palette index even for hidden cells.
	CellSamples []cellslicer.CellSample
	// Neighbors is the cell adjacency graph used by Dither, indexed
	// by visible-cell position (parallel to Cells). Empty in the
	// Phase-2 transition until Phase 3 lands; dither modes that need
	// neighbors degrade to "no error diffusion" until then.
	Neighbors [][]voxel.Neighbor
	// VisibleToCell[v] = global cell index (into the flattened
	// CellSamples list) for the v-th visible Cell. Used by Clip to
	// look up the dithered palette index per cell.
	VisibleToCell []int

	// CutFace, when Split is enabled, is one bool per cell parallel to
	// CellSamples (GLOBAL index, visible AND hidden): true if the cell
	// lies on a split cut face (surface normal aligned with the cut
	// plane, centroid on the plane). Empty in the unsplit pipeline. Most
	// cut-face cells are hidden (the cut exposes an interior surface), so
	// they're absent from Cells; the Clip stage flat-fills those hidden
	// cells with one filament while the thin visible rim dithers normally.
	CutFace []bool

	LayerH   float32
	CellSize float32
}

type stickerOutput struct {
	Decals []*voxel.StickerDecal
	// Model is the sticker substrate (scratch clone of either ColorModel or
	// the repaired Model, depending on opts.RepairEnabled()). The BFS may
	// have subdivided pathologically-large triangles in place. Decal TriUVs
	// index into THIS model's Faces, so downstream sampling and preview
	// rendering must use Model. nil when no stickers were built.
	Model *loader.LoadedModel
	// FromAlphaWrap is true when Model is a clone of a repaired mesh (the
	// alpha-wrap shell or the FWN remesh) rather than ColorModel. Voxelize
	// uses this to decide whether to do a single nearest-tri lookup
	// (Model == sample model) or two separate lookups.
	FromAlphaWrap bool

	// si is the spatial index over Model. Seeded inside the Sticker stage body on a
	// fresh build; nil after a disk-cache decode (the field is unexported,
	// gob skips it). Rebuilt by ensureSI() on first access. sync.Once
	// makes the lazy build safe against the disk-encode goroutine
	// triggered by setSticker — gob doesn't touch unexported fields, but
	// keeping the synchronization explicit lets the cache contract
	// "outputs are immutable after set" survive future concurrency.
	si     *voxel.SpatialIndex
	siOnce sync.Once
}

// ensureSI returns so.si, building it on first call. Safe to call from
// multiple goroutines; in practice the single pipeline worker is the only
// caller (the Voxelize stage body on the alpha-wrap branch).
func (so *stickerOutput) ensureSI() *voxel.SpatialIndex {
	so.siOnce.Do(func() {
		if so.si == nil && so.Model != nil {
			so.si = voxel.NewSpatialIndex(so.Model, 2)
		}
	})
	return so.si
}

// splitOutput is the result of cutting a watertight model in two and
// laying the halves out side-by-side on the bed. Halves are in bed
// coordinates (post-Layout); Xform[i] is the forward transform from
// original-mesh coords to bed coords for half i (Voxelize calls
// ApplyInverse to map cell centroids back to original coords for
// color sampling).
//
// When Options.Split.Enabled is false, splitOutput.Enabled is false
// and downstream stages take their non-split path.
//
// CONSUMERS MUST GATE ON `Enabled`, NEVER ON `Halves[i] == nil`.
// loader.LoadedModel.GobEncode handles nil receivers by encoding
// an empty model, which decodes as a non-nil zero LoadedModel. So
// after a disk-cache round-trip, Halves[0]/Halves[1] are non-nil
// even when Enabled is false. Only the Enabled bit is reliable.
type splitOutput struct {
	Enabled   bool
	Halves    [2]*loader.LoadedModel
	Xform     [2]split.Transform
	CutNormal [3]float64 // outward normal from half 0 toward half 1
	CutPlaneD float64
	// Connectors are the peg/pocket cylinders baked into the caps, in
	// original-mesh coords. Voxelize marks cells inside these cylinders
	// as cut-face so the recessed pocket / protruding peg walls get the
	// flat fill rather than a dithered ring. Empty when no connectors.
	Connectors []split.CutConnector
}

type paletteOutput struct {
	Palette       [][3]uint8
	PaletteTDs    []float32 // parallel to Palette; transmission distance (mm) for opacity-weighted dither
	PaletteLabels []string  // parallel to Palette; label from inventory (empty for locked/computed)
	// InfillIndex is the pre-swap index of the designated infill filament (see
	// designateInfill). Palette/PaletteTDs/PaletteLabels are stored in
	// export order (infill swapped to index 0, the "palette[0] = infill"
	// invariant); InfillIndex lets the GUI reconstruct the original
	// [locked..., auto...] ordering for its resolved-palette event. 0 = no swap.
	InfillIndex int
	Cells       []voxel.ActiveCell // copy with snapped colors
}

type ditherOutput struct {
	Assignments     []int32
	PatchMap        map[voxel.CellKey]int
	NumPatches      int
	PatchAssignment []int32
}

type clipOutput struct {
	ShellVerts       [][3]float32
	ShellFaces       [][3]uint32
	ShellAssignments []int32
	// ShellSectionIdx is parallel to ShellFaces; each entry is the
	// index into voxelizeOutput.Sections of the section that
	// produced this face, or -1 for faces that have no single
	// section (earcut cap interior triangles). Used by the
	// ShowSampledColors debug mode in RunCached.
	ShellSectionIdx []int32
	// ShellHalfIdx is parallel to ShellFaces; non-nil only when Split
	// is enabled, in which case each face is tagged with the half it
	// came from. Downstream Merge keeps it parallel through the
	// per-half merge pass; Export uses it (eventually) to emit one
	// 3MF <object> entry per half.
	ShellHalfIdx []byte
}

// mergeOutput has the same structure as clipOutput. When NoMerge is true,
// the slices alias the clip output (safe because nothing mutates them after
// caching).
type mergeOutput struct {
	ShellVerts       [][3]float32
	ShellFaces       [][3]uint32
	ShellAssignments []int32
	// ShellSectionIdx is parallel to ShellFaces. Carried through
	// only on the NoMerge path (and via the ShowSampledColors
	// debug bypass in RunCached); set to nil when merging because
	// MergeCoplanarTriangles groups faces by color and can't
	// preserve per-face section provenance.
	ShellSectionIdx []int32
	ShellHalfIdx    []byte // parallel to ShellFaces; nil when Split disabled
}

// --- Per-stage settings structs for cache key computation ---
//
// Each struct contains exactly the Options fields that affect that stage.
// stageFnv hashes the struct using binary.Write, so the key is type-safe and
// free of format-string ambiguities. The cumulative cascade is built by
// stageKey, which concatenates stageFnv values from StageParse (StageID 0)
// through the requested stage.

// parseSettings is what affects the parsed-from-file *LoadedModel.
// File-content invariants live elsewhere (the stageKey cascade adds the
// sha256 of the file's bytes, so identical bytes hit the same cache).
//
// ReloadSeq deliberately is NOT here. It's a frontend-only mechanism
// for re-triggering reactive $effects when the user re-selects the
// same input path; including it in the cache key would make cache
// hits depend on which UI gesture loaded the file (direct .glb open
// bumps reloadSeq; loading a .json settings file does not), even
// when the actual file content and pipeline settings are identical.
type parseSettings struct {
	Input       string
	ObjectIndex int
}

// preloadSettings is what affects StagePreload's scaled+normalized
// mesh: the scale factor and the optional target size. The cumulative
// cascade folds these into StageLoad's key too (stageKey concatenates
// stageFnv from StageParse through the requested stage), so a scale
// change still invalidates Load and everything downstream.
type preloadSettings struct {
	Scale   float32
	HasSize bool
	Size    float32
}

// loadSettings is what affects the heavy post-preload loadOutput:
// decimation and mesh repair. Scale/Size live in preloadSettings now
// (and cascade in via stageFnv(StagePreload)); the cumulative cascade
// key for StageLoad includes parseSettings via stageFnv(StageParse), so
// changing Input also invalidates StageLoad.
type loadSettings struct {
	MeshRepair      string
	AlphaWrapAlpha  float32
	AlphaWrapOffset float32
	// NozzleDiameter is the auto-fallback for AlphaWrapAlpha when it's 0,
	// and also drives the pre-/post-wrap decimate cellSize and error
	// budget inside Load. Including it here so changing the nozzle
	// invalidates Load when alpha-wrap is on.
	NozzleDiameter float32
	// NoSimplify gates the load-time decimate (every load) and the
	// post-wrap decimate substep. With NoSimplify on, the geometry mesh
	// and any alpha-wrap output are passed through verbatim, so the
	// cached loadOutput differs from the simplified case.
	NoSimplify bool
	// LayerHeight drives the Z pitch of the anisotropic fwn auto grid
	// (XY comes from NozzleDiameter, Z from LayerHeight). Hashed only in
	// fwn mode — see the cache-compat note in hashLoadSettings.
	LayerHeight float32
	// FWNDetailXY and FWNDetailZ are the fwn-only per-axis grid-pitch
	// overrides (mm; 0 = auto). Hashed only in fwn mode — see the
	// cache-compat note in hashLoadSettings.
	FWNDetailXY float32
	FWNDetailZ  float32
}

// effectiveMergeCells reports whether the Clip stage merges same-color
// cells per slab. It is the single source of truth for that predicate:
// the Clip stage (run.go) and the Clip cache key (hashClipSettings) MUST
// agree, or the cache serves a merged-cell blob for a per-cell request
// (or vice versa). Merging is the default win (clip time + triangle
// count); NoCellMerge opts out, and ShowSampledColors forces per-cell so
// the diagnostic keeps exact per-cell face provenance.
func effectiveMergeCells(opts Options) bool {
	return !opts.NoCellMerge && !opts.ShowSampledColors
}

func writeString(h hash.Hash64, s string) {
	binary.Write(h, binary.LittleEndian, uint32(len(s)))
	h.Write([]byte(s))
}

func writeFloat32(h hash.Hash64, f float32) {
	binary.Write(h, binary.LittleEndian, math.Float32bits(f))
}

func writeFloat64(h hash.Hash64, f float64) {
	binary.Write(h, binary.LittleEndian, math.Float64bits(f))
}

func writeBool(h hash.Hash64, b bool) {
	v := byte(0)
	if b {
		v = 1
	}
	h.Write([]byte{v})
}

func writeInt(h hash.Hash64, i int) {
	binary.Write(h, binary.LittleEndian, int64(i))
}

// Per-stage settings hashers, referenced by the stageDefs table. Each
// builds the stage's settings snapshot and writes its fingerprint —
// the byte sequence is the cache-compat contract (see
// StageDef.HashSettings). Salts (voxelize, dither) are written first
// so a deliberate invalidation is one added line.

func hashParseSettings(c *StageCache, h hash.Hash64, opts Options) {
	v := parseSettings{
		Input:       opts.Input,
		ObjectIndex: opts.ObjectIndex,
	}
	writeString(h, v.Input)
	writeInt(h, v.ObjectIndex)
	// Cache salt: "alphamode-v1" = the glTF loader now bakes per-face
	// FaceAlphaMode/FaceAlphaCutoff, and color sampling honors the glTF
	// alphaMode rules (OPAQUE ignores texture alpha; MASK applies the
	// cutoff). A model parsed before this field existed decodes it as nil,
	// which the sampler treats as the legacy "combine alpha as-is" path —
	// so without this salt a warm parse cache would keep dropping opaque-
	// material transparent texels. Bumping it forces a fresh parse.
	writeString(h, "alphamode-v1")
	// Cache salt, COLLADA inputs only: "dae-controller-v1" = the COLLADA
	// loader now emits <instance_controller> (skinned/morphed) meshes. A file
	// that mixes static and rigged geometry parsed fine before, minus the
	// rigged part, and nothing else in this key changes — so without the salt
	// a warm parse cache would keep returning the incomplete model. Scoped by
	// extension (a .zip may hold a .dae) so every other format's cache
	// survives.
	switch strings.ToLower(filepath.Ext(v.Input)) {
	case ".dae", ".zip":
		writeString(h, "dae-controller-v1")
	}
}

func hashPreloadSettings(c *StageCache, h hash.Hash64, opts Options) {
	v := preloadSettings{Scale: opts.Scale}
	if opts.Size != nil {
		v.HasSize = true
		v.Size = *opts.Size
	}
	// Cache salt: "scaledmaxextent-v1" = preloadOutput now carries
	// ScaledMaxExtentMM, which resolveFractionalOptions divides the
	// size-relative option fields by. A blob cached before this field
	// existed decodes it as the gob zero (0), which would make the
	// conversion no-op and treat fractions as raw mm. Bumping the salt
	// forces those stale preload blobs to be rebuilt.
	writeString(h, "scaledmaxextent-v1")
	writeFloat32(h, v.Scale)
	writeBool(h, v.HasSize)
	writeFloat32(h, v.Size)
}

func hashLoadSettings(c *StageCache, h hash.Hash64, opts Options) {
	v := loadSettings{
		MeshRepair:      opts.MeshRepair,
		AlphaWrapAlpha:  opts.AlphaWrapAlpha,
		AlphaWrapOffset: opts.AlphaWrapOffset,
		NozzleDiameter:  opts.NozzleDiameter,
		NoSimplify:      opts.NoSimplify,
		LayerHeight:     opts.LayerHeight,
		FWNDetailXY:     opts.FWNDetailXY,
		FWNDetailZ:      opts.FWNDetailZ,
	}
	// Cache-compat contract: the mode was once a bare AlphaWrap bool, so
	// "none" must reproduce the old false byte and "alphawrap" the old true
	// byte — this keeps existing warm caches valid across the enum
	// migration. "fwn" is new (no legacy key to preserve), so it writes the
	// same false byte here plus a distinct "repair-fwn-v1" marker below.
	writeBool(h, v.MeshRepair == RepairAlphaWrap)
	writeFloat32(h, v.AlphaWrapAlpha)
	writeFloat32(h, v.AlphaWrapOffset)
	writeFloat32(h, v.NozzleDiameter)
	writeBool(h, v.NoSimplify)
	if v.MeshRepair == RepairFWN {
		writeString(h, "repair-fwn-v2")
		// LayerHeight drives the auto Z pitch; FWNDetailXY/FWNDetailZ are
		// the fwn-only per-axis overrides (v2 replaced the old isotropic
		// AlphaWrapAlpha override). These writes are inside the fwn-only
		// block, so none/alphawrap keys stay byte-identical.
		writeFloat32(h, v.LayerHeight)
		writeFloat32(h, v.FWNDetailXY)
		writeFloat32(h, v.FWNDetailZ)
	}
}

// hashSplitSettings fingerprints what affects StageSplit's output.
// When Enabled is false, only the Enabled bit is hashed so a
// disabled-Split run produces the same downstream cache keys it would
// have produced before the Split feature shipped. Toggling other
// fields while Enabled=false does not invalidate the cache.
func hashSplitSettings(c *StageCache, h hash.Hash64, opts Options) {
	// When disabled, only the Enabled bit affects the key; this
	// preserves cache-hit equivalence with the pre-Split path.
	writeBool(h, opts.Split.Enabled)
	if opts.Split.Enabled {
		writeInt(h, opts.Split.Axis)
		writeFloat64(h, opts.Split.Offset)
		writeFloat64(h, opts.Split.TiltADeg)
		writeFloat64(h, opts.Split.TiltBDeg)
		writeString(h, opts.Split.ConnectorStyle)
		writeInt(h, opts.Split.ConnectorCount)
		writeFloat64(h, opts.Split.ConnectorDiamMM)
		writeFloat64(h, opts.Split.ConnectorDepthMM)
		writeFloat64(h, opts.Split.ClearanceMM)
		writeString(h, opts.Split.Orientation[0])
		writeString(h, opts.Split.Orientation[1])
		// splitOutput now carries Connectors (the peg/pocket cylinders),
		// which voxelize reads to flat-fill the mortise walls. A pre-fix
		// cached split output decodes with Connectors==nil (gob ignores the
		// new field), so without this salt a warm split cache would silently
		// skip the connector flat-fill. Salt only the split path — Load
		// (alpha-wrap) is upstream of this stage in the cumulative key
		// cascade, so its cache survives. "connectors-v1" = Connectors added.
		writeString(h, "connectors-v1")
	}
}

// hashStickerSettings fingerprints the Sticker stage. BaseColor /
// BaseColorMaterialX{,MTime,Size,TileMM,TriplanarSharpness} are
// included so any base-color change invalidates the sticker stage (the
// stage body deep-clones ColorModel into so.Model and the per-run
// base-color reapply does not patch that scratch copy — see
// hashVoxelizeSettings). Mesh repair changes the sticker substrate
// (repaired mesh vs. original mesh), so decals built for one substrate
// are invalid when the mode changes; AlphaWrapAlpha and AlphaWrapOffset
// live in the Load fingerprint, picked up via the cumulative stage-key
// cascade.
func hashStickerSettings(c *StageCache, h hash.Hash64, opts Options) {
	writeString(h, opts.BaseColor)
	writeString(h, opts.BaseColorMaterialX)
	writeFileStamp(h, opts.BaseColorMaterialX)
	writeFloat64(h, opts.BaseColorMaterialXTileMM)
	writeFloat64(h, opts.BaseColorMaterialXTriplanarSharpness)
	// Cache-compat contract (same as hashLoadSettings): none→old false
	// byte, alphawrap→old true byte, fwn→false byte + distinct marker.
	writeBool(h, opts.MeshRepair == RepairAlphaWrap)
	if opts.MeshRepair == RepairFWN {
		writeString(h, "repair-fwn-v1")
	}
	writeInt(h, len(opts.Stickers))
	for _, s := range opts.Stickers {
		writeString(h, s.ImagePath)
		// Stamp the image file (mtime + size, sentinel when unreadable) so
		// edits to the PNG invalidate the cached decal geometry/texels — see
		// writeFileStamp for why the size half is load-bearing.
		writeFileStamp(h, s.ImagePath)
		for _, c := range s.Center {
			writeFloat64(h, c)
		}
		for _, n := range s.Normal {
			writeFloat64(h, n)
		}
		for _, u := range s.Up {
			writeFloat64(h, u)
		}
		writeFloat64(h, s.Scale)
		writeFloat64(h, s.Rotation)
		writeFloat64(h, s.MaxAngle)
		writeString(h, s.Mode)
	}
}

// hashVoxelizeSettings fingerprints the Voxelize stage.
//
// BaseColor lives here (not in the Load fingerprint) because it only
// affects voxel cell coloring: a cheap per-run step (applyBaseColor)
// reapplies the override to the cached ColorModel, so Load caches
// survive base-color changes.
//
// Layer0XY/UpperXY/Layer0Z/UpperZ are the resolved voxel cell
// dimensions from voxelCellSizes (= the actual grid the stage builds
// against; that helper is the canonical computation). Hashing the
// resolved sizes — rather than the inputs that produce them (Printer,
// NozzleDiameter, LayerHeight, the OrcaSlicer process registry, the
// XY-scale knobs, …) — means any future change to cell-size derivation
// automatically invalidates the cache without anyone having to
// remember to add a field here.
//
// NoInteriorFaceFootprint changes which footprint the cellslicer
// builds (and thus which cap cells exist), so it must invalidate the
// voxelize cache when toggled.
func hashVoxelizeSettings(c *StageCache, h hash.Hash64, opts Options) {
	cells := voxelCellSizes(opts)
	// Cache salt: bump when the slab-partition geometry changes in a
	// way that the hashed settings below don't capture. "v2" = slab 0
	// now spans the first-layer height (SlabBoundaryPlanesFirst), so
	// caches built by the old uniform-layerH grid must be rebuilt.
	writeString(h, "slab-partition-v2")
	// Cache salt: "snap-preslice-v1" = cell-gen geometry is now snapped to
	// the clip's 1µm quantization grid before slicing (sliceSampleHalf), so
	// cell-to-slab assignment agrees with the clip's quantized SplitByPlane.
	// This shifts cells near off-grid slab planes (closes flat-top white
	// holes); caches from the un-snapped cell-gen are stale.
	writeString(h, "snap-preslice-v1")
	// Sampling salt: "visible-v1" = cell color sampling now prefers
	// the nearest exterior-visible face (SpatialIndex.FaceVisible)
	// over nearer hidden interior geometry, so cached sampled colors
	// from the visibility-blind sampler are stale.
	writeString(h, "visible-v1")
	// Sampling salt: "alongnormal-v1" = cell color is now sampled by
	// casting a ray from just outside the printed surface inward along
	// the surface normal and taking the first original-mesh hit
	// (voxel.SampleAlongNormal), instead of the laterally-nearest face.
	// Caches from the nearest-face sampler hold different colors.
	writeString(h, "alongnormal-v1")
	// Sampling salt: "colorcorrect-v1" = the brightness/contrast/saturation
	// adjustment and warp pins are now applied to each sampled color INSIDE
	// Voxelize (folded in from the former StageColorAdjust + StageColorWarp),
	// so color-aware segmentation and the sampled-color debug view see the
	// corrected colors. Caches from the post-voxelize-correction era hold raw
	// sampled colors and must rebuild. The settings themselves are hashed
	// below so changing a pin or slider rebuilds Voxelize.
	writeString(h, "colorcorrect-v1")
	// Sampling salt: "alphamode-v1" = color sampling now honors the glTF
	// material alphaMode (OPAQUE/MASK ignore the texture alpha channel for
	// both the kept/dropped decision AND the RGB composite; only BLEND/
	// legacy composites the texture over base color by texel alpha). Caches
	// from the always-honor-texture-alpha sampler hold different colors and
	// dropped/kept cells, so they must rebuild.
	writeString(h, "alphamode-v1")
	// Cache salt: "own-surface-cap-v1" = the buried-interior test no longer
	// drops a slab's own in-band surface (slabCoverRegions ownSurface), so
	// thin in-slab air slots between solid neighbours now get cells.
	writeString(h, "own-surface-cap-v1")
	// Cache salt: "plane-offset-v1" = slab planes sit a fixed quarter micron
	// off the vertex grid (cellslicer.planeOffsetUM), which the layer heights
	// hashed below don't capture.
	writeString(h, "plane-offset-v1")
	writeFloat32(h, opts.Brightness)
	writeFloat32(h, opts.Contrast)
	writeFloat32(h, opts.Saturation)
	writeInt(h, len(opts.WarpPins))
	for _, p := range opts.WarpPins {
		writeString(h, p.SourceHex)
		writeString(h, p.TargetHex)
		writeFloat64(h, p.Sigma)
	}
	writeFloat32(h, cells.Layer0XY)
	writeFloat32(h, cells.UpperXY)
	writeFloat32(h, cells.Layer0Z)
	writeFloat32(h, cells.UpperZ)
	writeString(h, opts.BaseColor)
	writeString(h, opts.BaseColorMaterialX)
	writeFileStamp(h, opts.BaseColorMaterialX)
	writeFloat64(h, opts.BaseColorMaterialXTileMM)
	writeFloat64(h, opts.BaseColorMaterialXTriplanarSharpness)
	writeBool(h, opts.NoInteriorFaceFootprint)
	// ColorAwareCells changes which cells the partition emits (colour-
	// segmented per-region tiling vs one Voronoi over the whole shell),
	// so toggling it must rebuild the voxelize cache.
	writeBool(h, opts.ColorAwareCells)
	if opts.ColorAwareCells {
		// Salt the colour-aware tiling so its caches rebuild when the
		// per-region seeding changes (baseline caches are unaffected).
		// "v2" = ring seeds thinned to kill the thin-band seed overlap.
		// "v3" = min-size merge target is now ΔE-aware (keeps the
		// high-contrast edge) and sub-cell tendrils of surviving regions
		// are ceded to the nearest neighbouring region
		// (reassignShallowNodes) instead of tiling into sliver cells.
		writeString(h, "colorcells-v3")
		// The ΔE threshold changes which colour edges become cuts.
		writeFloat64(h, opts.ColorRegionContrast)
	}
	// RejectColorOutliers changes each cell's averaged colour (drops stray
	// minority samples), so toggling it must rebuild the voxelize cache.
	writeBool(h, opts.RejectColorOutliers)
	if opts.Split.Enabled {
		// Voxelize emits a per-cell CutFace flag (and CellSample.Normal) for
		// the flat cut-face fill. Salt only the split path so non-split caches
		// are untouched. "v2" = CutFace is now indexed parallel to CellSamples
		// (global, incl. hidden cells) instead of to the visible Cells, so v1
		// caches hold a wrong-length slice and must rebuild. "v3" = CutFace
		// also includes connector pocket/peg cylinder cells.
		writeString(h, "cutface-v3")
	}
}

func hashPaletteSettings(c *StageCache, h hash.Hash64, opts Options) {
	writeInt(h, opts.NumColors)
	writeString(h, strings.Join(opts.LockedColors, ","))
	writeString(h, opts.InventoryFile)
	writeString(h, c.inventoryContents(opts.InventoryFile))
	writeInt(h, len(opts.InventoryColors))
	for _, col := range opts.InventoryColors {
		h.Write(col[:])
	}
	// Labels are length-prefixed strings, so a shorter InventoryLabels
	// slice produces a different hash than a longer one even without an
	// explicit count. This is intentional — label count tracks color count.
	for _, l := range opts.InventoryLabels {
		writeString(h, l)
	}
	// TD feeds the opacity-weighted dither (not palette selection, which is
	// color-only), so it must invalidate the cache. Length-prefix both TD
	// slices for the same reason the labels are length-sensitive above.
	writeInt(h, len(opts.InventoryTDs))
	for _, td := range opts.InventoryTDs {
		writeFloat64(h, float64(td))
	}
	// An unresolvable inventory collection and "no inventory requested at all"
	// both arrive here with the Inventory* slices empty, but select different
	// palettes: the former fills no free slots, the latter selects from the
	// built-in default color set (see buildPaletteConfig). Hash the flag or
	// one state's palette gets served for the other.
	writeBool(h, opts.InventoryUnavailable)
	writeInt(h, len(opts.LockedTDs))
	for _, td := range opts.LockedTDs {
		writeFloat64(h, float64(td))
	}
	writeFloat64(h, opts.ColorSnap)
	// Infill-filament designation happens in this stage (see designateInfill):
	// it can swap a different entry to palette index 0, so its inputs must
	// invalidate the palette cache. The salt forces a one-time rebuild of
	// pre-feature caches whose slot-0 choice used the old most-used-only rule.
	writeString(h, "palette-infill-v1")
	writeBool(h, opts.HonorTD)
	// Whether we are dithering at all picks the selection OBJECTIVE: runPalette
	// passes dithering = (Dither != "none") to voxel.ResolvePalette, which routes
	// to the TD-aware hull scorer when true and weightedNearestScore +
	// greedySwapSearch when false. The cumulative stage-key cascade does not
	// cover it (StageDither's ID is higher than StagePalette's), so hash it here
	// or toggling dither serves the palette selected for the other objective.
	// Hash the boolean, not the mode string: switching between two real dither
	// modes leaves the objective unchanged and must not rebuild this stage.
	writeBool(h, opts.Dither != "none")
	writeString(h, opts.InfillFilamentHex)
	// TD-aware selection scores subsets on effective colors under the neighbor
	// transmittance model: each entry composited toward the target-color mean by
	// its lateral leak β = 10^(−ℓ/TD), with the neighbor deviation filtered by the
	// entry's own hue T = (C/max(C))^κ. The in-plane path ℓ (simNeighborPathMM,
	// via DITHERFORGE_SIM_NEIGHBOR_PATH_MM) and κ (simKappa, via
	// DITHERFORGE_SIM_KAPPA) both drive which colors get picked, so both must
	// invalidate the palette cache. LayerHeight/ShellThickness are still hashed
	// (geometry). The v4 salt forces a one-time rebuild of caches whose selection
	// used the global-mean effective-color approximation (v3); v4 scores subsets
	// on per-sample effective colors with near-duplicate + predicted-usage nets.
	// v5 charges the wash-reach penalty on hull MEMBERSHIP (barycentric over the
	// enclosing simplex) instead of only the nearest vertex, so a translucent
	// filament pays for the interior coverage it fakes (see tdSelectState.score).
	// v6 adds the mix-spread (μ) and mix-complexity (ν) per-sample costs that
	// harden the scorer's global optimum against additive hull over-optimism, so
	// strong (exhaustive/VND) search is safe. v7 unifies the dithering=true
	// nominal path onto the per-sample TD-aware scorer (β forced to 0 when opaque)
	// with barycentric-membership usage prediction, changing honorTD=false
	// selections by design. v8 replaces the linear mix-spread tax μ·S with the
	// saturating form μ·S/(1 + S/S0) (mixSpreadSat), so palettes built from gamut
	// extremes are charged bounded graininess instead of unbounded distance.
	// v9 reformulates the wash (reach) penalty from the per-vertex washing sum
	// Σ bary_k·|eff_k − nom_k| to the bulk-reach shortfall max(0, dist(s,
	// hull(nominals of the supporting vertices)) − hullDist), which charges a
	// filament relied on ALONE for its full nominal distance while leaving
	// filaments that bracket the target free.
	// v10: DefaultTD changed from 1.0 to 0 (unspecified TD = fully opaque).
	// The GUI/settings path hashes the resolved TD values, but the
	// inventory-FILE path parses TDs inside the palette stage from the raw
	// file contents (hashed unchanged), so untagged inventory files flip
	// from β≈0.62 to β=0 without any key byte moving — the salt forces the
	// rebuild.
	writeString(h, "palette-td-aware-v10")
	writeFloat32(h, opts.LayerHeight)
	writeFloat32(h, opts.ShellThicknessMM)
	selEll, selKappa := simNeighborParams(opts.LayerHeight)
	writeFloat32(h, selEll)
	writeFloat64(h, selKappa)
	// The scorer's tuning constants (and their env overrides) change which subset
	// wins, so hash their EFFECTIVE values to keep weight tuning cache-safe. Fixed
	// field order below is the hash contract — never reorder without a salt bump.
	st := palette.EffectiveSelectionTuning()
	for _, v := range []float64{
		st.WashReachFactor,
		st.MixSpreadMu,
		st.MixComplexityNu,
		st.MixSpreadSat,
		st.DitherSpreadFactor,
		st.ChromaSpreadFalloff,
		st.NominalDupDeltaE,
		st.SelectEvalBudget,
		st.NumVNDAnchorStarts,
		st.VNDEvalCap,
		st.UsageDeadFraction,
		st.UsageSwapTolerance,
	} {
		writeFloat64(h, v)
	}
}

func hashDitherSettings(c *StageCache, h hash.Hash64, opts Options) {
	// Salt: bump when the dither *algorithm* changes (settings are unchanged but
	// cached outputs are stale). "perceptual-v1" = CIELAB nearest-color decision,
	// linear-light error. "td-v1" = opacity-mass TD weighting. "td-v2-
	// transmittance" = the dither now scores candidates by their predicted printed
	// appearance eff(c,t) = C + β·T∘(t−C) and diffuses t−eff(chosen) (full mass);
	// the old α/opacity-mass machinery is gone.
	writeString(h, "td-v2-transmittance")
	writeString(h, opts.Dither)
	writeFloat64(h, opts.RiemersmaInputBias)
	writeFloat64(h, opts.BlueNoiseTolerance)
	// RegionDither cuts the adjacency graph by colour before dithering, so
	// it changes the assignments for every mode and must invalidate the
	// cache. Write the flag unconditionally; only fold in the threshold
	// when it's actually consulted.
	writeBool(h, opts.RegionDither)
	if opts.RegionDither {
		writeFloat64(h, opts.RegionDitherDeltaE)
	}
	// HonorTD gates the opacity-weighted mix; toggling it changes the
	// dithered assignments and must invalidate the cache. Write it
	// unconditionally (not only when true) so the false key can't alias a
	// legacy entry computed when TD was always honored.
	writeBool(h, opts.HonorTD)
	// The transmittance dither decision depends on ℓ (simNeighborPathMM) and κ
	// (simKappa) exactly as the sim/selection do, so both must invalidate the
	// dither cache when overridden. Folded in only when HonorTD is on (otherwise
	// the model is opaque and neither is consulted).
	if opts.HonorTD {
		// Salt: "dither-neighborhood-ctx-v1" = the TD dither now scores each
		// candidate under the cell's REALIZED neighborhood (already-assigned
		// neighbors' nominal colors, unassigned = target) instead of assuming the
		// neighborhood equals the target, and diffuses the honest residual
		// t − eff(chosen, N). Translucent-palette assignments change; opaque
		// (HonorTD=false) keys are untouched, so this lives inside the HonorTD gate.
		writeString(h, "dither-neighborhood-ctx-v1")
		ell, kappa := simNeighborParams(opts.LayerHeight)
		writeFloat32(h, ell)
		writeFloat64(h, kappa)
	}
	// Layered TD model: fold its inputs into the key ONLY when it's active, so
	// an inactive-model key is byte-identical to a pre-feature key (existing
	// caches stay valid). LayerHeight matters here because layered dither
	// decisions depend on it directly (elsewhere it only reaches voxelize via
	// derived cell Z sizes).
	if opts.HonorTD && opts.TDModel == "layered" {
		// "v2": the infill color is now the designated infill filament (palette
		// index 0), which flows in through the palette-stage key chain, so the
		// old free-floating Options.InfillColor is no longer hashed here.
		writeString(h, "tdmodel-layered-v2")
		writeFloat32(h, opts.LayerHeight)
		writeFloat32(h, opts.ShellThicknessMM)
	}
}

// hashClipSettings fingerprints the clip-stage knobs. Beyond these the
// stage is invalidated by dependency cascade from Dither / Voxelize.
// The hashed bit is the *effective* same-color-cell merge decision
// (see effectiveMergeCells), so the cache key tracks exactly which
// clip path produced the output.
func hashClipSettings(c *StageCache, h hash.Hash64, opts Options) {
	writeBool(h, effectiveMergeCells(opts))
	// Cut-face flat fill (always on for splits) recolours hidden and
	// deep-visible cut-face cells at clip time, changing the output face
	// colours. Salt only the split path so non-split keys are unchanged;
	// the salt invalidates pre-feature split clip caches.
	if opts.Split.Enabled {
		// "v2" = seam rim band narrowed from 3 cell hops to 2
		// (cutFaceSeamBandCells), so the flat fill reaches one cell closer
		// to the visible perimeter.
		writeString(h, "cutface-fill-v2")
	}
}

func hashMergeSettings(c *StageCache, h hash.Hash64, opts Options) {
	writeBool(h, opts.NoMerge)
	// Invalidate mergeOutputs cached before the merging path preserved
	// per-face cell provenance (ShellSectionIdx). Stale blobs carry nil
	// there, silently disabling the per-cell print simulation.
	writeString(h, "merge-cellidx-v1")
}

// writeFileStamp hashes the on-disk identity of the file at path — its mtime
// (ns) and size (bytes) — so editing the file in place invalidates the stage
// key even though the path string (which callers hash separately) is unchanged.
// Both halves matter: a timestamp-preserving copy (cp -p, rsync -a, a restored
// backup) changes the size but not the mtime.
//
// An empty path writes the historical (0, 0) pair, so keys for the common
// "no such file configured" case stay byte-compatible with existing caches.
// A non-empty path that won't stat writes a distinct sentinel instead of
// nothing, so an unreadable file can never hash identically to a readable one.
func writeFileStamp(h hash.Hash64, path string) {
	var mtime, size int64
	if path != "" {
		info, err := os.Stat(path)
		if err != nil {
			writeString(h, "stat-error")
			return
		}
		mtime, size = info.ModTime().UnixNano(), info.Size()
	}
	binary.Write(h, binary.LittleEndian, mtime)
	binary.Write(h, binary.LittleEndian, size)
}

// materialXSampler returns the parsed-and-compiled materialx.Sampler
// for the package at path, memoized within the session by (path,
// mtime, size). Errors are cached so a malformed .mtlx isn't
// re-attempted on every call. Returns (nil, nil) for an empty path.
//
// Guarded by memoMu like the other memos (see the field doc): the debug
// readers resolve base-color overrides off the pipeline worker. The parse
// runs under the lock, so two callers racing on a cold memo parse the
// package once rather than twice.
func (c *StageCache) materialXSampler(path string) (materialx.Sampler, error) {
	if path == "" {
		return nil, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat %q: %w", path, err)
	}
	c.memoMu.Lock()
	defer c.memoMu.Unlock()
	if c.mtlxSamplerPath == path &&
		c.mtlxSamplerMtime.Equal(info.ModTime()) &&
		c.mtlxSamplerSize == info.Size() {
		return c.mtlxSampler, c.mtlxSamplerErr
	}
	doc, perr := materialx.ParsePackage(path)
	var s materialx.Sampler
	if perr == nil {
		s, perr = doc.DefaultBaseColorSampler()
	}
	c.mtlxSamplerPath = path
	c.mtlxSamplerMtime = info.ModTime()
	c.mtlxSamplerSize = info.Size()
	c.mtlxSampler = s
	c.mtlxSamplerErr = perr
	return s, perr
}

// stageFnv hashes a single stage's settings to a uint64. Used as the
// per-stage component of the cumulative stageKey.
func (c *StageCache) stageFnv(stage StageID, opts Options) uint64 {
	h := fnv.New64a()
	stageDefs[stage].HashSettings(c, h, opts)
	return h.Sum64()
}

// allocOutput returns a fresh, zero-valued pointer of the right type for the
// given stage, suitable for gob-decoding into. Returning a typed pointer (not
// "any") matters because gob.Decode needs the concrete type behind any.
func allocOutput(stage StageID) any {
	return stageDefs[stage].Alloc()
}

// hitSource indicates where a cache hit came from. Currently only the
// disk tier produces hits (in-process compressed-byte caching was
// removed because the OS page cache + pipelineRun memoization already
// cover what it would have provided).
type hitSource int

const (
	hitMiss hitSource = iota
	hitDisk
)

// get returns the cached output for the given stage and opts, or nil on
// miss. Every stage is treated identically — there are no stages with
// special caching rules.
func (c *StageCache) get(stage StageID, opts Options) any {
	v, _ := c.getWithSource(stage, opts)
	return v
}

// has reports whether a disk blob exists for this stage+opts, without
// reading it. Cheap (one stat) — used to begin UI progress before the
// slow read+decode in getWithSource.
func (c *StageCache) has(stage StageID, opts Options) bool {
	key := c.stageKey(stage, opts)
	if key == "" || c.disk == nil {
		return false
	}
	return c.disk.Has(stageSubdir(stage), key)
}

// getWithSource is get plus an indicator of where the hit came from.
// On a hit, decodes the blob into a freshly allocated output struct.
// A blob that fails to decode (corrupted file, format change) is
// deleted so the next access misses cleanly and recomputes.
func (c *StageCache) getWithSource(stage StageID, opts Options) (any, hitSource) {
	key := c.stageKey(stage, opts)
	if key == "" || c.disk == nil {
		return nil, hitMiss
	}
	subdir := stageSubdir(stage)
	blob := c.disk.GetBlob(subdir, key)
	if blob == nil {
		return nil, hitMiss
	}
	out := allocOutput(stage)
	if out == nil {
		return nil, hitMiss
	}
	if err := cacheblob.Decode(blob, out); err != nil {
		c.disk.Remove(subdir, key)
		return nil, hitMiss
	}
	return out, hitDisk
}

// set spawns a goroutine that encodes output and writes the resulting
// blob to disk. Description and cost are filled in by stampCost,
// which runStageCached calls after the body returns and the
// wall-clock duration is known.
//
// Encoding happens off the calling goroutine deliberately: encoding a
// multi-hundred-MB stage output allocates aggressively, and doing
// that synchronously on the pipeline worker thread piled on memory
// pressure right before CGO calls into native libraries (alpha-wrap,
// renderer). That timing reliably tripped a SIGSEGV in a C++ runtime
// signal handler that wasn't SA_ONSTACK-clean. Async encoding spreads
// the allocation pressure over time and keeps the calling goroutine
// thin.
//
// Lifetime: after set returns, the caller's local pointer is the
// only live decoded copy. The encoder goroutine reads it
// concurrently with downstream stages; concurrent reads of immutable
// data are race-free, but the caller must not mutate. Post-processing
// that needs to change a stage output goes through the stage's After
// hook, which replaces the value copy-on-write rather than editing the
// object the encoder is walking (see StageDef.After).
func (c *StageCache) set(stage StageID, opts Options, output any) {
	key := c.stageKey(stage, opts)
	if key == "" || c.disk == nil {
		return
	}
	subdir := stageSubdir(stage)
	c.diskWrites.Add(1)
	go func() {
		defer c.diskWrites.Done()
		blob, err := cacheblob.Encode(output)
		if err != nil {
			return
		}
		c.disk.SetBlob(subdir, key, blob)
	}()
}

// stampCost back-fills the disk-side meta sidecar with description and
// wall-clock cost for the entry the most recent typed setter wrote.
// Async; tracked by diskWrites so shutdown waits for it.
//
// Best-effort under same-key contention: if two pipeline runs produce
// the same key in quick succession, their stampCost goroutines may
// land out of order, leaving the meta with the wrong cost. The blob
// is still correct (last writer wins on the data file too) and an
// off-by-one cost only mildly skews future eviction scoring; not
// worth a per-key serializer.
func (c *StageCache) stampCost(stage StageID, opts Options, cost time.Duration) {
	key := c.stageKey(stage, opts)
	if key == "" || c.disk == nil {
		return
	}
	subdir := stageSubdir(stage)
	description := stageDescription(stage, opts)
	c.diskWrites.Add(1)
	go func() {
		defer c.diskWrites.Done()
		c.disk.RecordCost(subdir, key, description, cost)
	}()
}

// Typed getters — return the concrete output type for each stage.
// Used by callers outside the pipeline-run flow (e.g. pipeline.go's
// post-run consumers, applyBaseColor). The per-stage Run methods use
// runStage's generic c.get instead.

func (c *StageCache) getParse(opts Options) *loader.LoadedModel {
	v := c.get(StageParse, opts)
	if v == nil {
		return nil
	}
	return v.(*loader.LoadedModel)
}

func (c *StageCache) getPreload(opts Options) *preloadOutput {
	v := c.get(StagePreload, opts)
	if v == nil {
		return nil
	}
	return v.(*preloadOutput)
}

func (c *StageCache) getLoad(opts Options) *loadOutput {
	v := c.get(StageLoad, opts)
	if v == nil {
		return nil
	}
	return v.(*loadOutput)
}

func (c *StageCache) getVoxelize(opts Options) *voxelizeOutput {
	v := c.get(StageVoxelize, opts)
	if v == nil {
		return nil
	}
	return v.(*voxelizeOutput)
}

func (c *StageCache) getPalette(opts Options) *paletteOutput {
	v := c.get(StagePalette, opts)
	if v == nil {
		return nil
	}
	return v.(*paletteOutput)
}

func (c *StageCache) getMerge(opts Options) *mergeOutput {
	v := c.get(StageMerge, opts)
	if v == nil {
		return nil
	}
	return v.(*mergeOutput)
}
