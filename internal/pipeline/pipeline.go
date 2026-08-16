// Package pipeline implements the core ditherforge processing pipeline:
// load model, validate, remesh, and export to 3MF.
package pipeline

import (
	"context"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rtwfroody/ditherforge/internal/export3mf"
	"github.com/rtwfroody/ditherforge/internal/loader"
	"github.com/rtwfroody/ditherforge/internal/palette"
	"github.com/rtwfroody/ditherforge/internal/plog"
	"github.com/rtwfroody/ditherforge/internal/progress"
	"github.com/rtwfroody/ditherforge/internal/voxel"
)

// Options controls the pipeline behavior. Both front ends build it from
// the shared settings JSON via internal/settings.ToOptions (the GUI in
// ProcessPipeline, the CLI in main); a few fields (Force, ReloadSeq) are
// runtime-only and layered on by the caller, not part of the JSON.
type Options struct {
	Input        string
	NumColors    int
	LockedColors []string
	Scale        float32
	Output       string
	BaseColor    string // hex color for untextured faces (e.g. "#FF0000"); empty = use model default
	// BaseColorMaterialX is the path to a .mtlx file or a .zip archive
	// containing one (with adjacent textures) applied to untextured
	// faces as a procedural or image-backed base color. When non-empty
	// it takes precedence over BaseColor. Cache invalidation tracks
	// the file's mtime + size; in-place edits without mtime change
	// won't be picked up.
	BaseColorMaterialX string
	// BaseColorMaterialXTileMM scales positions before sampling the
	// MaterialX graph: a value of 10 means one shading-unit cycle of
	// the procedural maps to 10 mm of object space. Zero or negative
	// is treated as 1 mm (i.e. raw position).
	BaseColorMaterialXTileMM float64
	// BaseColorMaterialXTriplanarSharpness controls the blend
	// weighting for image-backed graphs that get triplanar-projected
	// onto untextured faces. Higher values produce sharper transitions
	// between the three axis-aligned projections (closer to a hard box
	// map); lower values blend more softly. Zero or negative falls
	// back to a sensible default (4). Ignored by purely position-
	// driven graphs (marble, brick).
	BaseColorMaterialXTriplanarSharpness float64
	NozzleDiameter                       float32
	LayerHeight                          float32
	// Printer is the printer profile ID (e.g. "snapmaker_u1") used when
	// writing the 3MF project settings. Empty = export3mf.DefaultPrinterID.
	// NozzleDiameter selects the matching nozzle variant within that printer.
	Printer         string
	InventoryFile   string
	InventoryColors [][3]uint8 `json:"InventoryColors,omitempty"`
	InventoryLabels []string   `json:"InventoryLabels,omitempty"` // parallel to InventoryColors
	InventoryTDs    []float32  `json:"InventoryTDs,omitempty"`    // parallel to InventoryColors; transmission distance (mm), 0 = default opaque
	// InventoryUnavailable marks a named inventory collection that could not
	// be resolved on this machine (settings.ToOptions leaves the Inventory*
	// slices empty in that case). It separates "the user asked for an
	// inventory we can't find" from "no inventory was requested at all": the
	// former proceeds on the locked palette colors only, the latter keeps the
	// built-in default color set. Without the distinction, a settings file
	// naming a collection this machine doesn't have would silently fill the
	// free palette slots with built-in filaments the user doesn't own, and
	// the exported 3MF would print with the wrong assignments.
	InventoryUnavailable bool `json:"InventoryUnavailable,omitempty"`
	// InventoryCollection is the requested collection name. Informational
	// only — it names the collection in the InventoryUnavailable warning and
	// error; it never selects anything, so it is deliberately not hashed
	// into the palette stage key.
	InventoryCollection string    `json:"InventoryCollection,omitempty"`
	LockedTDs           []float32 `json:"LockedTDs,omitempty"` // parallel to LockedColors; transmission distance (mm), 0 = default opaque
	// InfillFilamentHex optionally forces which resolved palette entry becomes
	// the infill filament (palette index 0). "#RRGGBB" (case-insensitive); ""
	// = auto-designate (see designateInfill). When it names no palette entry
	// the pipeline falls through to auto.
	InfillFilamentHex string `json:"InfillFilamentHex,omitempty"`
	// HonorTD enables the opacity-weighted dither: each filament's TD
	// scales how much it contributes per cell (translucent colors get more
	// area). Default true at every real entry point (GUI checkbox / CLI
	// --honor-td). When false, palette alphas are forced nil and every
	// dither mode reverts to the plain area-weighted mix (TD ignored).
	HonorTD bool `json:"HonorTD"`
	// TDModel selects how HonorTD's translucency compensation works: "" (or
	// "area") = the legacy opacity-weighted area mix (AlphaFromTD/PaletteAlphas);
	// "layered" = the infill-aware N-crossing Beer–Lambert model that quantizes
	// the dither against effective colors (voxel.EffectivePalette). Only
	// consulted when HonorTD is true. See docs/td-translucency-model.md.
	TDModel string `json:"TDModel,omitempty"`
	// ShellThicknessMM is the printed wall thickness (mm) the layered TD model
	// integrates the infill leak over; ignored unless TDModel == "layered".
	// Derived from the selected printer's process profile (wall_loops × wall
	// line widths, via export3mf.ShellThicknessMM); not user-settable. Left
	// zero when the layered model is inactive (neither hashed nor read then).
	ShellThicknessMM float32 `json:"ShellThicknessMM,omitempty"`
	// InfillColor is DEPRECATED and no longer read by the pipeline: the layered
	// TD model now blends toward the designated infill filament (palette index
	// 0, see designateInfill / InfillFilamentHex) instead of a free-floating
	// color. The field is retained so old settings JSON still decodes.
	InfillColor [3]uint8 `json:"InfillColor,omitempty"`
	// ColorAwareCells segments each slab's surface shell by colour and
	// tiles each monochrome region independently, so cell boundaries land
	// on colour boundaries (a checkerboard tiles into pure black / white
	// cells instead of straddling cells that average to grey). Sub-cell
	// colour features are merged away (no region smaller than one cell).
	// Off by default; opt-in via CLI --color-aware-cells.
	ColorAwareCells bool `json:"ColorAwareCells"`
	// ColorRegionContrast is the segmentation cut threshold in standard
	// CIE76 ΔE units (only meaningful when ColorAwareCells is on): a colour
	// boundary becomes a cell boundary only where neighbouring surface
	// colours differ by more than this. Low (~5) cuts almost any edge;
	// higher (~20-30) ignores soft shading and cuts only crisp edges. 0
	// cuts on any difference.
	ColorRegionContrast float64 `json:"ColorRegionContrast"`
	// RegionDither confines the dither so quantization error never bleeds
	// across a colour boundary: the cell adjacency graph is cut wherever
	// neighbouring cell colours differ by more than RegionDitherDeltaE
	// (CIE76), and each resulting colour region is dithered in isolation.
	// This stops a grey region's diffused error from speckling an adjacent
	// solid black or white region. Independent of ColorAwareCells (works
	// with it on or off); off by default. Applies to every dither mode.
	RegionDither bool `json:"RegionDither"`
	// RegionDitherDeltaE is the colour-boundary threshold for RegionDither
	// in standard CIE76 ΔE units. Smooth gradients (small per-cell steps)
	// stay connected and keep diffusing; sharp jumps above this are cut.
	// Only consulted when RegionDither is on.
	RegionDitherDeltaE float64 `json:"RegionDitherDeltaE"`
	// RejectColorOutliers drops minority outlier samples when colouring a
	// cell: each cell's interior colour samples are grouped by CIE76 ΔE,
	// and when one cluster holds at least 75% of the sampling weight, only
	// that dominant cluster is averaged into the cell colour (the stray 1-2
	// samples that crossed a colour boundary into the cell are discarded).
	// Cells with no clearly dominant cluster (genuinely mixed/dithered
	// regions) keep the full average, so dithering is unaffected. On by
	// default; toggling it rebuilds the voxelize cache.
	RejectColorOutliers bool `json:"RejectColorOutliers"`
	Brightness          float32
	Contrast            float32
	Saturation          float32
	Dither              string
	// RiemersmaInputBias is the per-cell input-bias maximum used by
	// the Riemersma dither (only consulted when Dither == "riemersma").
	// 0..1; higher = stronger pull toward nearest-input palette,
	// suppressing chroma-balancing oscillation in flat near-palette
	// regions at the cost of more posterization in textured regions.
	// 0 = pure Riemersma (no bias). Pipeline default is
	// voxel.RiemersmaInputBiasDefault.
	RiemersmaInputBias float64
	// BlueNoiseTolerance is the per-cell projection-error tolerance
	// (in 8-bit RGB Euclidean units) for the simplex-adaptive dither.
	// Smaller = higher K (less wander shows up as visible far-palette
	// picks but more drift); larger = lower K (closer-to-input picks
	// but per-cell drift accumulates). Retained for compatibility and
	// research tuning; the production "bn-adapt-5" mode pins tolerance
	// to 5 (see internal/pipeline/run.go) and does NOT consult this
	// field, so ballot elections and the product refer to the same
	// algorithm. Pipeline default is voxel.BlueNoiseAdaptiveTolDefault.
	BlueNoiseTolerance float64
	NoMerge            bool
	NoSimplify         bool
	Size               *float32
	Force              bool
	ReloadSeq          int64 // bumped to force re-read of the same input file
	// LegacyAbsoluteUnits marks options that came from a pre-0.9.6 settings
	// file, where the size-relative fields (Split.Offset, Stickers[].Center,
	// Stickers[].Scale, BaseColorMaterialXTileMM) hold absolute mm rather
	// than a fraction of the scaled model's max extent. When set, RunCached's
	// resolveFractionalOptions skips the fraction→mm conversion and uses the
	// values as-is. Set by the caller (CLI) after settings.Load reports a
	// legacy file; the GUI always sends fractions, so it leaves this false.
	LegacyAbsoluteUnits bool `json:"-"`
	Stats               bool
	ColorSnap           float64
	WarpPins            []WarpPin `json:"WarpPins,omitempty"`
	Stickers            []Sticker `json:"Stickers,omitempty"`
	ObjectIndex         int       `json:"ObjectIndex"` // -1 = all objects, >=0 = specific object
	// MeshRepair selects the pre-clip mesh-repair method: RepairNone,
	// RepairFWN (winding-number remesh, internal/fwnrepair), or
	// RepairAlphaWrap (CGAL alpha wrap, internal/alphawrap). "" == none.
	MeshRepair string
	// AlphaWrapAlpha is the alpha-wrap probe radius in RepairAlphaWrap
	// mode (mm; 0 = auto = NozzleDiameter). Consulted only in alpha-wrap
	// mode — the fwn path uses FWNDetailXY/FWNDetailZ instead.
	AlphaWrapAlpha  float32
	AlphaWrapOffset float32 // mm; alpha-wrap surface offset, 0 = auto (alpha / 30). Unused by FWN.
	// FWNDetailXY and FWNDetailZ override the RepairFWN grid pitch per axis
	// (mm; 0 = auto — XY from NozzleDiameter, Z from LayerHeight). Each axis
	// is independently overridable; they are ignored outside fwn mode.
	FWNDetailXY float32
	FWNDetailZ  float32
	// Layer0AdhesionXYScale multiplies the layer-0 minimum feature
	// size — the printer-profile InitialLayerLineWidth when a profile
	// is resolved, else the bare nozzle diameter. >1 enlarges first-
	// layer cells for bed adhesion (heavily dithered first layers
	// print as larger plastic blobs that stick). 0 / negative treats
	// as 1.
	Layer0AdhesionXYScale float32
	// UpperLayerXYScale multiplies the upper-layer minimum feature
	// size — the printer-profile LineWidth when a profile is
	// resolved, else the bare nozzle diameter. >1 gives coarser
	// color detail with fewer primitives. 0 / negative treats as 1.
	UpperLayerXYScale float32
	Split             SplitSettings `json:"Split,omitempty"`
	// NoInteriorFaceFootprint disables the interior-horizontal-face
	// footprint augmentation in Voxelize (see
	// cellslicer.InteriorHorizontalFootprints). Default false = feature
	// ON: thin horizontal sheets that fall between two slab planes (e.g.
	// an alpha-wrapped single-surface roof) are projected into the slab
	// footprint so cap detection sees them. Set true to fall back to the
	// pure bounding-plane footprint — an advanced/diagnostic knob, mainly
	// for A/B timing of the augmentation's cost.
	NoInteriorFaceFootprint bool `json:"NoInteriorFaceFootprint,omitempty"`

	// NoCellMerge disables same-color cell merging in the Clip stage (see
	// cellslicer.ClipMeshToMergedCellsManifold). Default false = merging is
	// ON: within each slab, adjacent same-kind cells of the same dithered
	// color are paired (at most two per group) and clipped against one
	// merged prism in a single Manifold intersection instead of one per
	// cell, cutting boolean count and removing internal seams between
	// same-color cells. Because colors come from Dither, it never affects
	// the dithered output — it only changes clip time and triangle count
	// (faster, fewer triangles). Set true to clip every cell individually.
	// Merging is also forced off under ShowSampledColors, which needs
	// per-cell face provenance.
	NoCellMerge bool `json:"NoCellMerge,omitempty"`

	// ShowSampledColors is a diagnostic mode: when true, the output
	// mesh's per-face colors come from each face's originating
	// section's RAW SAMPLED RGB instead of its dithered palette
	// index. Bypasses the palette/dither stage for visualization
	// only. Use to isolate sampling bugs from dither/palette bugs:
	// if an artifact is visible in the sampled-color view, it's in
	// SampleSectionColors (or upstream slicer geometry); if only in
	// the normal view, it's in dither/palette/mesh-emission.
	ShowSampledColors bool `json:"ShowSampledColors,omitempty"`
}

// Mesh-repair modes for Options.MeshRepair. RepairNone leaves the input
// mesh untouched; the other two rebuild a watertight geometry skin that
// is distinct from the color model.
const (
	RepairNone      = "none"
	RepairFWN       = "fwn"
	RepairAlphaWrap = "alphawrap"
)

// RepairEnabled reports whether a repair method is active (fwn or
// alphawrap). "" counts as none. When true the geometry mesh is a
// rebuilt skin distinct from the color model.
func (o Options) RepairEnabled() bool {
	return o.MeshRepair == RepairFWN || o.MeshRepair == RepairAlphaWrap
}

// SplitSettings controls the optional Split stage that cuts a model
// into two halves with peg/pocket connectors and lays them out
// side-by-side on the bed. The zero value disables the stage; the
// pipeline runs bit-identically to the pre-Split path. See
// docs/SPLIT.md for the architecture.
type SplitSettings struct {
	Enabled          bool
	Axis             int     // 0=X, 1=Y, 2=Z
	Offset           float64 // model-space, along Axis
	TiltADeg         float64 // tilt the cut plane about its in-plane U axis, degrees (0 = axis-aligned)
	TiltBDeg         float64 // tilt the cut plane about its in-plane V axis, degrees (0 = axis-aligned)
	ConnectorStyle   string  // "none", "pegs", "pegs-high", "dowels"
	ConnectorCount   int     // 0 = auto, 1..3 explicit
	ConnectorDiamMM  float64
	ConnectorDepthMM float64
	ClearanceMM      float64
	// Orientation per half: which model-space axis points up (+Z on
	// the bed). One of "z-up", "z-down", "x-up", "x-down", "y-up",
	// "y-down". Empty / legacy ("original", "seam-*") / unknown values
	// are treated as "z-up".
	Orientation [2]string
}

// Sticker defines a PNG image to apply onto the voxelized mesh surface.
type Sticker struct {
	ImagePath string     `json:"ImagePath"`
	Center    [3]float64 `json:"Center"`   // world-space placement point
	Normal    [3]float64 `json:"Normal"`   // surface normal at placement
	Up        [3]float64 `json:"Up"`       // camera up vector at placement time
	Scale     float64    `json:"Scale"`    // world-unit width of sticker
	Rotation  float64    `json:"Rotation"` // degrees, around surface normal
	MaxAngle  float64    `json:"MaxAngle"` // max inter-triangle angle (degrees) for flood-fill; 0 = no limit
	Mode      string     `json:"Mode"`     // "projection" (default) or "unfold"
}

// WarpPin maps a source image color to a target filament color for RBF warping.
type WarpPin struct {
	SourceHex string  `json:"sourceHex"` // e.g. "#FF0000"
	TargetHex string  `json:"targetHex"` // e.g. "#00FF00"
	Sigma     float64 `json:"sigma"`     // falloff in delta-E units; 0 = auto
}

// Callbacks groups optional callbacks for a pipeline run.
type Callbacks struct {
	// OnInputMesh receives:
	//   mesh         — the preview-format mesh data
	//   previewScale — multiply by this to convert pipeline coords back to preview coords
	//   nativeExtentMM — native max bounding-box extent in mm
	//   bboxMin, bboxMax — original-mesh-coord bbox (in mm, post-scale, post-normalizeZ).
	//                       Used by the Split Settings panel to size the
	//                       offset slider per axis.
	OnInputMesh func(mesh *MeshData, previewScale, nativeExtentMM float32, bboxMin, bboxMax [3]float32)
	// OnStickerOverlay is fired when stickers are placed on a mesh
	// distinct from the input mesh — i.e. the alpha-wrap surface. The
	// overlay should be rendered on top of the input mesh, biased
	// slightly toward the camera to avoid z-fighting. nil call when
	// alpha-wrap is off (the overlay is already baked into the input
	// mesh's StickerUVs in that case).
	OnStickerOverlay func(*MeshData, float32)
	// OnAlphaWrappedMesh fires after the load stage when mesh repair
	// (fwn or alpha-wrap) is enabled, carrying the repaired geometry
	// mesh (flat-shaded, no UVs or textures) so the frontend can offer
	// a "show repaired" toggle in the Input Model panel. Called with
	// mesh=nil when repair is off so the frontend can drop any stale
	// repaired mesh and force the toggle back to the input view.
	OnAlphaWrappedMesh func(*MeshData, float32)
	// OnOutputPreviewMesh fires from inside the geometry stages
	// (load-time decimation, alpha-wrap, split) with a flat-grey
	// snapshot of the output geometry so the Output Model viewer shows
	// the model taking shape before colours are computed. The mesh is
	// already scaled to the GUI's preview-mm frame. It fires ONLY when a
	// stage actually recomputes (cache miss); a warm-cache re-run (e.g.
	// a colour-only change) skips these stages, leaving the previous
	// output in place rather than flashing back to grey.
	OnOutputPreviewMesh func(*MeshData, float32)
	// OnPalette receives the resolved palette in GUI order ([locked...,
	// auto...]) plus the TD-effective colors (parallel, same order): what each
	// filament looks like once the translucent shell washes it toward the
	// infill filament. The effective colors are computed centrally here
	// because only the pipeline knows the true infill (export-ordered
	// palette[0]) and the resolved shell thickness — callers must NOT treat
	// their slice's index 0 as the infill.
	OnPalette func(pal [][3]uint8, tds []float32, labels []string, effective [][3]uint8)
	// OnWarning is called for non-fatal user-facing notices (e.g. an
	// LSCM solve that didn't converge cleanly). kind is a stable
	// identifier (see progress package constants) that lets the
	// frontend route specific warnings to inline banners adjacent to
	// the offending input; "" routes to the generic status line.
	OnWarning func(kind, message string)
	Progress  progress.Tracker
}

// MeshData holds flat arrays for 3D preview rendering.
type MeshData struct {
	Vertices   []float32 `json:"Vertices"`   // flat [x,y,z, x,y,z, ...]
	Faces      []uint32  `json:"Faces"`      // flat [i,j,k, i,j,k, ...]
	FaceColors []uint16  `json:"FaceColors"` // flat [r,g,b, r,g,b, ...] per face (uint16 to avoid base64 JSON encoding of []uint8)
	// SimFaceColors is the per-face print-simulation color (same flat rgb
	// shape as FaceColors, 0-255). Each output face takes its cell's
	// neighbor-blended effective color (voxel.EffectiveCellColors), so the
	// print-sim preview reads per-cell rather than as a global 4-color
	// remap. Nil when no filament is translucent or the merge dropped cell
	// provenance (the frontend/CLI then fall back to the global effective
	// palette). Delivered binary alongside FaceColors, never JSON-encoded.
	SimFaceColors  []uint16  `json:"-"`
	UVs            []float32 `json:"UVs,omitempty"`            // flat [u,v, u,v, ...] per vertex, optional
	Textures       []string  `json:"Textures,omitempty"`       // base64 JPEG images, optional
	FaceTextureIdx []int32   `json:"FaceTextureIdx,omitempty"` // per-face texture index; -1 = use FaceColors

	// Sticker overlay: per-face sticker UVs referencing a combined atlas texture.
	StickerUVs      []float32 `json:"StickerUVs,omitempty"`      // flat [u,v, u,v, ...] per face-vertex (nFaces*6), nil if no stickers
	StickerFaceMask []uint8   `json:"StickerFaceMask,omitempty"` // 1 per face: 1=has sticker, 0=none, nil if no stickers
	StickerBounds   []float32 `json:"StickerBounds,omitempty"`   // flat [minU,maxU,minV,maxV, ...] per face (nFaces*4), atlas sub-region for shader clamping
	StickerAtlas    string    `json:"StickerAtlas,omitempty"`    // base64 encoded atlas image, empty if no stickers

	// FaceAlpha (one byte per face, 0..255) carries per-face alpha for
	// the input preview so it can render translucent faces faithfully
	// instead of collapsing them to a binary visibility decision.
	// Combines material alpha, base-color alpha, and (for vertex-
	// colored faces) the face's average vertex alpha. Texture alpha is
	// NOT folded in — the texture path handles that per-pixel via
	// alpha-blended materials. Nil when every face is fully opaque so
	// opaque models carry no extra payload.
	FaceAlpha []uint8 `json:"FaceAlpha,omitempty"`

	// FaceRenderClass (one byte per face) tells the renderer how to draw
	// each face: 0 = opaque (depth on, no alpha test), 1 = cutout
	// (per-fragment alpha test, depth on — transparent texels discarded,
	// opaque ones write depth), 2 = blend (alpha-blended, depth writes
	// off — genuinely translucent materials). Derived from the material's
	// declared properties only; the texture's per-pixel alpha is resolved
	// per-fragment at draw time rather than collapsed to a per-face flag.
	// Nil when every face is plain opaque.
	FaceRenderClass []uint8 `json:"FaceRenderClass,omitempty"`
	// BaseColorAtlas carries a packed image of per-triangle MaterialX
	// patches plus per-face-vertex UVs into the atlas. When non-nil
	// the frontend renders the input mesh with this atlas mapped via
	// the per-face-vertex UVs, replacing the flat per-face colors.
	// Nil when no MaterialX override is active.
	BaseColorAtlas *BaseColorAtlas `json:"BaseColorAtlas,omitempty"`
}

// BaseColorAtlas is a packed atlas of per-triangle MaterialX bake
// patches. Each triangle gets a rectangular patch sized to its bbox
// in a frame aligned with its longest edge: width tier from the
// bbox's extent along that edge, height tier from the third
// vertex's perpendicular distance from it. Long thin triangles thus
// get wide-but-short patches; equilateral ones get square patches.
// Patch sizes come from a small set of tiers (powers of 2);
// (Wt, Ht) buckets are grid-packed and stacked vertically into one
// atlas image.
//
// Per-face-vertex UVs (FaceVertexUVs) put each vertex at the texel
// center it was baked at, so GPU sampling at any in-triangle UV
// reads the correct pre-baked value. Vertex order follows the
// original face's vertices (the bake's internal A/B/C reorder
// chosen by longest-edge selection is undone before writing).
type BaseColorAtlas struct {
	// Image is a base64-encoded PNG of the atlas (with a "png:" or
	// "jpeg:" prefix matching the existing convention used by
	// MeshData.Textures and StickerAtlas).
	Image string `json:"Image"`
	// Width / Height are the atlas dimensions in pixels.
	Width  int32 `json:"Width"`
	Height int32 `json:"Height"`
	// FaceVertexUVs holds nFaces*6 floats — [u, v] per face-vertex
	// (3 vertices × 2 coords). Non-indexed: each face has its own 3
	// UVs even when faces share vertices in the geometry, since the
	// atlas patch is per-triangle. Values are normalized to [0, 1].
	FaceVertexUVs []float32 `json:"FaceVertexUVs"`
}

// ProcessResult summarizes a completed pipeline run (stages 0–6, no file export).
type ProcessResult struct {
	NeedsForce    bool
	ModelExtentMM float32
	OutputMesh    *MeshData `json:"-"` // sent async via events, not in JSON response
	// WrappedMesh is the repaired-geometry output (post-decimate) in the
	// same coord system as OutputMesh. Populated only when mesh repair is
	// enabled (opts.RepairEnabled()); nil otherwise. Used by tests that want to compare the
	// sampled mesh against the *actual* input to the cellslicer (the
	// wrap) rather than the original model — wrap-induced divergence
	// (e.g. sealing open windows with surfaces at unexpected depths)
	// would otherwise pollute cellslicer-correctness metrics.
	WrappedMesh *MeshData `json:"-"`
	// DebugSourceMesh is the geometry fed INTO the clip stage (the split
	// halves assembled in bed space, or lo.Model unsplit), in the same
	// frame as OutputMesh. Populated only when DITHERFORGE_FLIP_REPORT is
	// set, so the CLI can render it culled/unculled and compare its
	// top-down back-faces against the output's (the white-holes probe).
	DebugSourceMesh *MeshData `json:"-"`
	Duration        time.Duration
	// ColorUsage is a read-only per-palette-color summary of the finished
	// output mesh (triangles assigned to each color). It is derived AFTER the
	// mesh is built and never feeds back into the pipeline, so it cannot change
	// output. Ordered by palette index (locked slots first, then auto), the
	// same order the palette-resolved event uses.
	ColorUsage []ColorUsage
}

// ColorUsage reports how much of the final output mesh a single palette color
// accounts for. Purely observational run feedback for the GUI.
type ColorUsage struct {
	PaletteIndex int    `json:"paletteIndex"`
	Hex          string `json:"hex"`       // "#RRGGBB"
	Triangles    int    `json:"triangles"` // faces assigned to this color
}

// computeColorUsage histograms per-face palette assignments into per-color
// triangle counts. Read-only: it reads the finished mesh's assignments and the
// resolved palette, mutating nothing.
func computeColorUsage(assignments []int32, paletteRGB [][3]uint8) []ColorUsage {
	usage := make([]ColorUsage, len(paletteRGB))
	for i, p := range paletteRGB {
		usage[i] = ColorUsage{
			PaletteIndex: i,
			Hex:          fmt.Sprintf("#%02X%02X%02X", p[0], p[1], p[2]),
		}
	}
	for _, a := range assignments {
		if a >= 0 && int(a) < len(usage) {
			usage[a].Triangles++
		}
	}
	return usage
}

// PrepareResult summarizes the Prepare phase (kept for CLI backward compat).
type PrepareResult struct {
	NeedsForce    bool    // true if model exceeds size limit and Force was not set
	ModelExtentMM float32 // actual extent when NeedsForce is true
}

// Result summarizes a completed pipeline run (kept for CLI backward compat).
type Result struct {
	OutputPath string
	FaceCount  int
	Duration   time.Duration
	OutputMesh *MeshData
}

// RunCached executes the pipeline using a demand-driven, make-style
// driver: each pipeline output we actually need is requested by name,
// and only its transitive dependencies are loaded if any of them missed
// the cache. On a fully-warm cache, only Load + Sticker (for previews),
// Palette (for color mapping), and Merge (for output mesh) are read
// from disk; everything between Sticker and Merge can stay on disk
// untouched.
func RunCached(ctx context.Context, cache *StageCache, opts Options, cb *Callbacks) (*ProcessResult, error) {
	// Validate inputs before any expensive work.
	switch opts.Dither {
	case "dlc-d30-p7", "floyd-steinberg", "riemersma", "bn-adapt-5", "none":
	default:
		return nil, fmt.Errorf("invalid --dither %q: must be dlc-d30-p7, floyd-steinberg, riemersma, bn-adapt-5, or none", opts.Dither)
	}

	// Extract callbacks, using safe defaults for nil.
	var onInputMesh func(*MeshData, float32, float32, [3]float32, [3]float32)
	var onStickerOverlay func(*MeshData, float32)
	var onAlphaWrappedMesh func(*MeshData, float32)
	var onOutputPreview func(*MeshData, float32)
	var onPalette func([][3]uint8, []float32, []string, [][3]uint8)
	var onWarning func(kind, message string)
	var tracker progress.Tracker = progress.NullTracker{}
	if cb != nil {
		onInputMesh = cb.OnInputMesh
		onStickerOverlay = cb.OnStickerOverlay
		onAlphaWrappedMesh = cb.OnAlphaWrappedMesh
		onOutputPreview = cb.OnOutputPreviewMesh
		onPalette = cb.OnPalette
		onWarning = cb.OnWarning
		if cb.Progress != nil {
			tracker = cb.Progress
		}
	}

	start := time.Now()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Heartbeat guarantee: any running stage that goes silent for
	// progress.HeartbeatInterval gets a liveness tick on trackers
	// that implement progress.Heartbeater (the GUI), so the frontend
	// can distinguish "still computing" from "hung". Trackers that
	// don't implement it (CLI, tests) are forwarded unchanged.
	mon := progress.NewMonitor(tracker)
	defer mon.Stop()

	// Option-level warnings. Emitted here, once per run and before any stage
	// resolves, because the stages that act on these conditions are cached:
	// warning from inside a stage body would go silent on a cache hit, and
	// the GUI would show a healthy-looking run.
	warnUnavailableInventory(mon, opts)
	warnOffGridLayerHeight(mon, opts)

	r := &pipelineRun{
		ctx:             ctx,
		cache:           cache,
		opts:            opts,
		tracker:         mon,
		onWarning:       onWarning,
		onOutputPreview: onOutputPreview,
	}

	// Convert the size-relative option fields (stored as a fraction of the
	// scaled model's max extent) into absolute pipeline-mm, before any stage
	// that consumes them resolves. Needs the scaled extent from StagePreload.
	if err := r.resolveFractionalOptions(); err != nil {
		return nil, err
	}

	// Early bare input preview: as soon as the model is loaded and
	// scaled (StagePreload), push it to the GUI — before the slow
	// decimate/alpha-wrap "Preparing geometry" stage. Stickers and any
	// MaterialX base-color bake arrive in the fuller re-emit below, once
	// Load resolves ("show bare model first, update later").
	if onInputMesh != nil {
		pl, err := r.Preload()
		if err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		mesh := ScalePreviewMesh(pl.InputMesh, pl.PreviewScale)
		bboxMin, bboxMax := modelBBox(pl.Model)
		onInputMesh(mesh, pl.PreviewScale, pl.ExtentMM, bboxMin, bboxMax)
	}

	// Load — needed for the input preview, extent check, and the
	// downstream output texture source. applyBaseColor runs inside.
	lo, err := r.Load()
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Force check (between load and voxelize). Use the original
	// (unwrapped) mesh — the wrap inflates extents by `offset` on
	// every side.
	if !opts.Force {
		ext := modelMaxExtent(lo.ColorModel)
		if ext > 300 {
			return &ProcessResult{
				NeedsForce:    true,
				ModelExtentMM: ext,
			}, nil
		}
	}

	// Load-phase profiling escape hatch (env-gated, harmless when unset):
	// stop the pipeline right after StageLoad so a CPU profile captures
	// only Parse+Preload+Load. Returns a minimal result.
	if os.Getenv("DITHERFORGE_STOP_AFTER_LOAD") != "" {
		plog.Printf("DITHERFORGE_STOP_AFTER_LOAD: stopping after load (%.1fs total)", time.Since(start).Seconds())
		return &ProcessResult{ModelExtentMM: modelMaxExtent(lo.ColorModel)}, nil
	}

	// Sticker — needed for the input preview overlay.
	so, err := r.Sticker()
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if lo.ColorModel != nil {
		// Re-emit the input mesh with stickers / base-color baked in —
		// but ONLY when that actually changes how the model looks versus
		// the bare preview already pushed above. The bare emit ships the
		// (potentially huge) input mesh once; re-sending an identical
		// mesh just to "confirm it" would double the upload for nothing.
		//
		// The full mesh differs from the bare one exactly when in-mesh
		// decals are baked (non-alpha-wrap stickers) or a base-color
		// override (solid or MaterialX) recolors FaceBaseColor / adds an
		// atlas. Alpha-wrap stickers ride a SEPARATE overlay mesh
		// (onStickerOverlay below), so they don't change the input mesh
		// itself. Keying on opts.* (not on a per-run "has stickers" flag)
		// is what makes DISABLING work: when the user turns stickers or
		// the override off, the condition goes false, we skip the
		// re-emit, and the always-on bare emit above already shows the
		// correct, un-stickered model.
		if onInputMesh != nil {
			previewModel := lo.ColorModel
			var bakedDecals []*voxel.StickerDecal
			if so != nil && so.Model != nil && !so.FromAlphaWrap {
				previewModel = so.Model
				bakedDecals = so.Decals
			}
			overrideActive := opts.BaseColor != "" || opts.BaseColorMaterialX != ""
			if len(bakedDecals) > 0 || overrideActive {
				mesh := buildInputMeshData(previewModel)
				mesh.BaseColorAtlas = lo.BaseColorAtlas
				if len(bakedDecals) > 0 {
					mesh = attachStickerOverlay(mesh, bakedDecals)
				}
				mesh = ScalePreviewMesh(mesh, lo.PreviewScale)
				// Original-mesh-coord bbox (mm, post-scale,
				// post-normalizeZ) for the Split UI offset slider. The
				// bare emit already sent this; resend so a skipped bare
				// (e.g. nil callback at that point) can't leave it stale.
				bboxMin, bboxMax := modelBBox(lo.ColorModel)
				onInputMesh(mesh, lo.PreviewScale, lo.ExtentMM, bboxMin, bboxMax)
			}
		}

		// The overlay and wrapped-mesh callbacks always fire (even when
		// the input re-emit is skipped): they own separate preview meshes
		// and must run every time to CLEAR stale state when the user
		// disables alpha-wrap stickers or the wrapped-view toggle.
		if onAlphaWrappedMesh != nil {
			var wrapped *MeshData
			if opts.RepairEnabled() && lo.Model != nil && lo.Model != lo.ColorModel {
				wrapped = buildWrappedMeshData(lo.Model)
				wrapped = ScalePreviewMesh(wrapped, lo.PreviewScale)
			}
			onAlphaWrappedMesh(wrapped, lo.PreviewScale)
		}

		if onStickerOverlay != nil {
			var overlay *MeshData
			if so != nil && so.FromAlphaWrap && len(so.Decals) > 0 {
				overlay = buildStickerOverlayMesh(so.Model, so.Decals)
				if overlay != nil {
					overlay = ScalePreviewMesh(overlay, lo.PreviewScale)
				}
			}
			onStickerOverlay(overlay, lo.PreviewScale)
		}
	}

	// Palette — needed for output color mapping; also fires
	// onPalette so the GUI can show the resolved palette while
	// the rest of the pipeline finishes.
	po, err := r.Palette()
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if onPalette != nil {
		// po.Palette is in export order (infill at index 0). The GUI expects the
		// resolved palette in [locked..., auto...] order, so undo the infill
		// swap on copies before firing the event (leaving po untouched for the
		// export-ordered downstream stages).
		//
		// The TD-effective colors are computed HERE, on the export-ordered
		// palette, so the GUI swatches match the neighbor-model print
		// simulation (voxel.EffectiveCellColors / SimFaceColors): each entry is
		// composited toward the area-weighted mean of the voxelized target
		// colors by its lateral leak β. The Voxelize output is cached, so this
		// is a cheap hit here. If it is somehow unavailable, fall back to the
		// infill-composite EffectivePalette (true infill is po.Palette[0]
		// before the un-swap below). The effective slice gets the same un-swap
		// so it stays parallel to what the callback receives.
		var eff [][3]uint8
		if len(po.Palette) > 0 {
			if vo, verr := r.Voxelize(); verr == nil && vo != nil {
				ell, kappa := simNeighborParams(r.opts.LayerHeight)
				eff = voxel.NeighborEffectivePalette(po.Palette, po.PaletteTDs,
					vo.Cells, ell, kappa)
			} else {
				eff = voxel.EffectivePalette(po.Palette, po.PaletteTDs,
					r.opts.LayerHeight, r.opts.ShellThicknessMM, po.Palette[0])
			}
		}
		dp, dt, dl := po.Palette, po.PaletteTDs, po.PaletteLabels
		if po.InfillIndex != 0 && po.InfillIndex < len(dp) {
			dp = append([][3]uint8(nil), po.Palette...)
			dt = append([]float32(nil), po.PaletteTDs...)
			dl = append([]string(nil), po.PaletteLabels...)
			dp[0], dp[po.InfillIndex] = dp[po.InfillIndex], dp[0]
			if po.InfillIndex < len(dt) {
				dt[0], dt[po.InfillIndex] = dt[po.InfillIndex], dt[0]
			}
			if po.InfillIndex < len(dl) {
				dl[0], dl[po.InfillIndex] = dl[po.InfillIndex], dl[0]
			}
			eff[0], eff[po.InfillIndex] = eff[po.InfillIndex], eff[0]
		}
		onPalette(dp, dt, dl, eff)
	}

	// Merge — the final output mesh. On a warm cache this is the
	// only intermediate stage we touch; Voxelize/Palette/Dither/Clip
	// stay on disk and are never read.
	//
	// ShowSampledColors debug bypass: skip Merge (which would erase
	// per-face section provenance via coplanar coalescing) and
	// synthesize the mergeOutput from the unmerged Clip output. The
	// post-processing below uses mo.ShellSectionIdx + the
	// voxelizeOutput's per-section sampled colors to recolor faces.
	var mo *mergeOutput
	if opts.ShowSampledColors {
		co, err := r.Clip()
		if err != nil {
			return nil, err
		}
		mo = &mergeOutput{
			ShellVerts:       co.ShellVerts,
			ShellFaces:       co.ShellFaces,
			ShellAssignments: co.ShellAssignments,
			ShellSectionIdx:  co.ShellSectionIdx,
			ShellHalfIdx:     co.ShellHalfIdx,
		}
	} else {
		mo, err = r.Merge()
		if err != nil {
			return nil, err
		}
	}

	// Build output preview mesh from merge result + palette.
	outModel := buildOutputModel(lo.ColorModel, mo)
	outputMesh := buildMeshData(outModel, mo.ShellAssignments, po.Palette)
	// Per-cell print-simulation colors. Only worthwhile when some filament is
	// translucent AND the merge preserved per-face cell provenance
	// (ShellSectionIdx); otherwise the frontend/CLI fall back to the global
	// effective-palette remap. Voxelize/Dither are warm in the stage cache
	// here (the run just finished), so these accessors don't re-run anything.
	if mo.ShellSectionIdx != nil && len(po.Palette) > 0 &&
		anyTranslucentTD(po.PaletteTDs, r.opts.LayerHeight, r.opts.ShellThicknessMM) {
		if vo, verr := r.Voxelize(); verr == nil {
			if do, derr := r.Dither(); derr == nil {
				outputMesh.SimFaceColors = buildSimFaceColors(vo, do, po, mo, r.opts)
			}
		}
	}
	if opts.ShowSampledColors && mo.ShellSectionIdx != nil {
		vo, err := r.Voxelize()
		if err != nil {
			return nil, err
		}
		cellColors := make([][3]uint8, len(vo.CellSamples))
		for i, s := range vo.CellSamples {
			cellColors[i] = s.Color
		}
		overrideFaceColorsFromSamples(outputMesh, mo.ShellSectionIdx, cellColors)
	}
	if opts.Stats {
		printStats(mo.ShellAssignments, po.Palette)
	}

	var wrappedMesh *MeshData
	if opts.RepairEnabled() && lo.Model != nil && lo.Model != lo.ColorModel {
		wrappedMesh = buildWrappedMeshData(lo.Model)
	}

	return &ProcessResult{
		OutputMesh:      outputMesh,
		WrappedMesh:     wrappedMesh,
		DebugSourceMesh: r.debugSourceMesh,
		Duration:        time.Since(start),
		ColorUsage:      computeColorUsage(mo.ShellAssignments, po.Palette),
	}, nil
}

// Run executes the full pipeline with a fresh cache, then exports the file.
// Convenience wrapper for CLI.
func Run(ctx context.Context, opts Options) (*PrepareResult, *Result, error) {
	// Validate output before doing any work.
	outputExt := strings.ToLower(filepath.Ext(opts.Output))
	if outputExt != ".3mf" {
		return nil, nil, fmt.Errorf("output must be .3mf, got %q", outputExt)
	}

	cache := NewStageCache()
	pr, err := RunCached(ctx, cache, opts, &Callbacks{
		Progress: progress.NewCLITracker(),
	})
	if err != nil {
		return nil, nil, err
	}
	if pr.NeedsForce {
		return &PrepareResult{
			NeedsForce:    true,
			ModelExtentMM: pr.ModelExtentMM,
		}, nil, nil
	}

	faceCount, err := ExportFile(cache, opts, opts.Output, export3mf.Options{
		PrinterID:      opts.Printer,
		NozzleDiameter: opts.NozzleDiameter,
		LayerHeight:    opts.LayerHeight,
		AppVersion:     VersionSemver,
	})
	if err != nil {
		return nil, nil, err
	}

	prepResult := &PrepareResult{}
	result := &Result{
		OutputPath: opts.Output,
		FaceCount:  faceCount,
		Duration:   pr.Duration,
		OutputMesh: pr.OutputMesh,
	}
	return prepResult, result, nil
}

// ExportFile writes a 3MF file using cached pipeline results. The opts must
// be the same Options object used in the most recent successful RunCached
// call so the cache lookups hit.
// Returns the number of faces in the output.
func ExportFile(cache *StageCache, opts Options, outputPath string, exportOpts export3mf.Options) (int, error) {
	return ExportFileWithAssignments(cache, opts, outputPath, exportOpts, nil)
}

// ExportFileWithAssignments is ExportFile, but paints the output faces with the
// caller-supplied per-face palette indices instead of the pipeline's own. The
// override must be parallel to the output faces (as returned by
// OutputFaceAssignments); pass nil to use the pipeline's assignments. Used by
// the swatch export to force every plate to only its two filaments.
func ExportFileWithAssignments(cache *StageCache, opts Options, outputPath string, exportOpts export3mf.Options, assignments []int32) (int, error) {
	// Stage outputs are written to disk asynchronously by runStage, and
	// ExportFile reads them back from disk. After a fresh RunCached the
	// writes may still be in flight (a 1M-face merge encode takes
	// seconds). Block on them so the lookups below see the just-written
	// blobs instead of reporting "pipeline has not been run yet".
	cache.WaitForDiskWrites()

	// Resolve the size-relative option fields to absolute mm exactly as
	// RunCached did, so the stage cache keys below match the blobs the run
	// wrote. RunCached mutates a copy of opts via resolveFractionalOptions;
	// our caller still holds the unresolved (fractional) opts. Without this,
	// Split.Offset (and the other fractional fields) differ, every downstream
	// key misses, and export reports "pipeline has not been run yet".
	if pre := cache.getPreload(opts); pre != nil {
		opts = applyFractionalOptions(opts, float64(pre.ScaledMaxExtentMM))
	}

	lo := cache.getLoad(opts)
	po := cache.getPalette(opts)
	mo := cache.getMerge(opts)
	if lo == nil || po == nil || mo == nil {
		return 0, fmt.Errorf("pipeline has not been run yet")
	}

	outModel := buildOutputModel(lo.ColorModel, mo)

	shellAssignments := mo.ShellAssignments
	if assignments != nil {
		if len(assignments) != len(mo.ShellFaces) {
			return 0, fmt.Errorf("assignment override has %d entries, want %d output faces",
				len(assignments), len(mo.ShellFaces))
		}
		shellAssignments = assignments
	}

	plog.Printf("Exporting %s...", outputPath)
	tExport := time.Now()
	if err := export3mf.Export(outModel, shellAssignments, outputPath, po.Palette, exportOpts); err != nil {
		return 0, fmt.Errorf("exporting 3MF: %w", err)
	}
	plog.Printf("Exported in %.1fs", time.Since(tExport).Seconds())

	return len(outModel.Faces), nil
}

// ResolvedPalette returns the resolved palette of a completed run, in export
// order (infill at index 0), reading the cached Palette-stage output. The opts
// must be the same Options used in the most recent successful RunCached call so
// the cache lookup hits (the size-relative fields are resolved here exactly as
// ExportFile does). Returns an error if the palette stage has not been run.
func ResolvedPalette(cache *StageCache, opts Options) (pal [][3]uint8, tds []float32, labels []string, err error) {
	if pre := cache.getPreload(opts); pre != nil {
		opts = applyFractionalOptions(opts, float64(pre.ScaledMaxExtentMM))
	}
	po := cache.getPalette(opts)
	if po == nil {
		return nil, nil, nil, fmt.Errorf("pipeline has not been run yet")
	}
	return po.Palette, po.PaletteTDs, po.PaletteLabels, nil
}

// OutputFaceAssignments returns the final (post-merge) output mesh together
// with the per-face palette-index assignment and the resolved palette, reading
// the same cached stage outputs ExportFile uses. It is the printable geometry:
// verts/faces in pipeline-mm (Z-up), assignments parallel to faces (index into
// palette, export order). The opts must match the most recent RunCached call.
func OutputFaceAssignments(cache *StageCache, opts Options) (verts [][3]float32, faces [][3]uint32, assignments []int32, palette [][3]uint8, err error) {
	cache.WaitForDiskWrites()
	if pre := cache.getPreload(opts); pre != nil {
		opts = applyFractionalOptions(opts, float64(pre.ScaledMaxExtentMM))
	}
	po := cache.getPalette(opts)
	mo := cache.getMerge(opts)
	if po == nil || mo == nil {
		return nil, nil, nil, nil, fmt.Errorf("pipeline has not been run yet")
	}
	return mo.ShellVerts, mo.ShellFaces, mo.ShellAssignments, po.Palette, nil
}

// UpperCellSizeMM returns the upper-layer voxel cell width (mm) a run with the
// given options would use — the printer profile's line width times the upper
// XY scale, or the nozzle-diameter fallback. Callers synthesizing geometry at
// cell resolution (e.g. swatch plates) size their features to this so one
// feature maps to roughly one voxel cell.
func UpperCellSizeMM(opts Options) float32 {
	return voxelCellSizes(opts).UpperXY
}

// SlabHeightsMM returns the two vertical slab heights a run with the given
// options would use: layer0Z is the first slab (the profile's initial-layer
// print height) and upperZ every slab above it, matching the cellslicer's
// SlabBoundaryPlanesFirst(zMin, zMax, layer0Z, upperZ) partition. Callers
// synthesizing geometry with layer-height granularity in Z (e.g. swatch plates)
// align their rows to [0, layer0Z], then upperZ increments, so each pipeline
// cell samples exactly one row.
func SlabHeightsMM(opts Options) (layer0Z, upperZ float32) {
	c := voxelCellSizes(opts)
	return c.Layer0Z, c.UpperZ
}

// buildOutputModel constructs a LoadedModel from merge output, suitable for
// export or preview mesh building.
//
// When the merge output carries a per-face HalfIdx (Split was
// enabled), the result's FaceMeshIdx is populated from it and
// NumMeshes is set to 2. export3mf.splitModelByMesh reads these to
// emit one `<object>` entry per half (each with its own vertex
// table), so the two laid-out halves export as sibling parts the
// slicer treats as independent printable objects.
// overrideFaceColorsFromSamples rewrites outputMesh.FaceColors so
// each face's RGB is its originating section's raw sampled color
// (looked up by faceSection[fi] in sectionColors). Faces with
// faceSection[fi] < 0 (interior fill triangles that don't trace back
// to a sampled cell) are left at their dithered-palette color so the
// unsampled fallback geometry still has *some* color. Used only when
// opts.ShowSampledColors is set.
func overrideFaceColorsFromSamples(mesh *MeshData, faceSection []int32, sectionColors [][3]uint8) {
	if mesh == nil || len(mesh.FaceColors) == 0 {
		return
	}
	nFaces := len(mesh.FaceColors) / 3
	if len(faceSection) != nFaces {
		return
	}
	for fi := 0; fi < nFaces; fi++ {
		sid := faceSection[fi]
		if sid < 0 || int(sid) >= len(sectionColors) {
			continue
		}
		c := sectionColors[sid]
		mesh.FaceColors[3*fi+0] = uint16(c[0])
		mesh.FaceColors[3*fi+1] = uint16(c[1])
		mesh.FaceColors[3*fi+2] = uint16(c[2])
	}
}

// simNeighborPathOverride / simKappaOverride are the environment overrides for
// the neighbor mixing model's calibrated (ℓ, κ) pair, shared by the per-cell
// print simulation (voxel.EffectiveCellColors), TD-aware selection and the
// transmittance dither. Negative means "not set" (garbage is ignored).
var simNeighborPathOverride = func() float32 {
	if s := os.Getenv("DITHERFORGE_SIM_NEIGHBOR_PATH_MM"); s != "" {
		if v, err := strconv.ParseFloat(s, 32); err == nil && v > 0 {
			return float32(v)
		}
	}
	return -1
}()

var simKappaOverride = func() float64 {
	if s := os.Getenv("DITHERFORGE_SIM_KAPPA"); s != "" {
		if v, err := strconv.ParseFloat(s, 64); err == nil && v >= 0 {
			return v
		}
	}
	return -1
}()

// simNeighborParams resolves the neighbor mixing model's (ℓ mm, κ) for a run:
// the per-layer-height swatch calibration (palette.NeighborModelForLayer),
// with either component overridable from the environment
// (DITHERFORGE_SIM_NEIGHBOR_PATH_MM / DITHERFORGE_SIM_KAPPA). ℓ and κ are a
// calibrated pair; the overrides exist for recalibration experiments.
func simNeighborParams(layerHeightMM float32) (float32, float64) {
	ell, kappa := palette.NeighborModelForLayer(float64(layerHeightMM))
	if simNeighborPathOverride > 0 {
		ell = float64(simNeighborPathOverride)
	}
	if simKappaOverride >= 0 {
		kappa = simKappaOverride
	}
	return float32(ell), kappa
}

// anyTranslucentTD reports whether any palette entry leaks light through the
// shell (palette.TDLeak > 0) at the given geometry — i.e. whether the per-cell
// print simulation would differ from the plain dither at all.
func anyTranslucentTD(tds []float32, layerHeightMM, shellThicknessMM float32) bool {
	for _, td := range tds {
		if palette.TDLeak(float64(td), float64(layerHeightMM), float64(shellThicknessMM)) > 0 {
			return true
		}
	}
	return false
}

// buildSimFaceColors computes the per-output-face print-simulation color
// buffer (flat rgb per face, 0-255) for outputMesh. Each face is colored by
// its cell's neighbor-blended effective color; faces with no usable per-cell
// provenance fall back to the global effective palette, and finally to gray.
func buildSimFaceColors(vo *voxelizeOutput, do *ditherOutput, po *paletteOutput, mo *mergeOutput, opts Options) []uint16 {
	simEll, simK := simNeighborParams(opts.LayerHeight)
	cellEff := voxel.EffectiveCellColors(vo.Cells, do.Assignments, po.Palette,
		po.PaletteTDs, vo.Neighbors, simEll, 2, simK)

	// Global cell index (into CellSamples) -> visible-cell index.
	globalToVisible := make([]int, len(vo.CellSamples))
	for i := range globalToVisible {
		globalToVisible[i] = -1
	}
	for v, g := range vo.VisibleToCell {
		if g >= 0 && g < len(globalToVisible) {
			globalToVisible[g] = v
		}
	}

	// Export-order effective palette (parallel to ShellAssignments) for the
	// fallback when a face has no per-cell provenance.
	var globalEff [][3]uint8
	if len(po.Palette) > 0 {
		globalEff = voxel.EffectivePalette(po.Palette, po.PaletteTDs,
			opts.LayerHeight, opts.ShellThicknessMM, po.Palette[0])
	}

	nFaces := len(mo.ShellFaces)
	sim := make([]uint16, nFaces*3)
	for f := 0; f < nFaces; f++ {
		var c [3]uint8
		resolved := false
		if f < len(mo.ShellSectionIdx) {
			if g := mo.ShellSectionIdx[f]; g >= 0 && int(g) < len(globalToVisible) {
				if v := globalToVisible[int(g)]; v >= 0 && v < len(cellEff) {
					c = cellEff[v]
					resolved = true
				}
			}
		}
		if !resolved && f < len(mo.ShellAssignments) {
			if a := int(mo.ShellAssignments[f]); a >= 0 && a < len(globalEff) {
				c = globalEff[a]
				resolved = true
			}
		}
		if !resolved {
			c = [3]uint8{defaultGray, defaultGray, defaultGray}
		}
		sim[f*3] = uint16(c[0])
		sim[f*3+1] = uint16(c[1])
		sim[f*3+2] = uint16(c[2])
	}
	return sim
}

func buildOutputModel(srcModel *loader.LoadedModel, mo *mergeOutput) *loader.LoadedModel {
	placeholder := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	placeholder.SetNRGBA(0, 0, color.NRGBA{128, 128, 128, 255})
	var textures []image.Image
	if len(srcModel.Textures) > 0 {
		textures = srcModel.Textures[:1]
	} else {
		textures = []image.Image{placeholder}
	}

	out := &loader.LoadedModel{
		Vertices:       mo.ShellVerts,
		Faces:          mo.ShellFaces,
		UVs:            make([][2]float32, len(mo.ShellVerts)),
		Textures:       textures,
		FaceTextureIdx: make([]int32, len(mo.ShellFaces)),
	}
	if mo.ShellHalfIdx != nil {
		faceMeshIdx := make([]int32, len(mo.ShellHalfIdx))
		for i, h := range mo.ShellHalfIdx {
			faceMeshIdx[i] = int32(h)
		}
		out.FaceMeshIdx = faceMeshIdx
		out.NumMeshes = 2
	}
	return out
}

// voxelCells captures the XY widths and Z heights that drive the
// voxel grid and downstream decimation budgets. Returned by
// voxelCellSizes. Each grid has its own XY width (Layer0XY /
// UpperXY) and Z height (Layer0Z / UpperZ); for printers without a
// separate first-layer height the two Z values are equal.
type voxelCells struct {
	Layer0XY float32
	UpperXY  float32
	Layer0Z  float32
	UpperZ   float32
}

// offGridWarnKey dedups the "no exact process for this layer height"
// warning across the many cache-key derivations stageFnv runs.
type offGridWarnKey struct {
	printerID   string
	nozzle      float32
	layerHeight float32
}

var offGridWarned sync.Map

// resolveProcessProfile resolves the OrcaSlicer printer/nozzle/process that a
// pipeline run maps to, applying the same DefaultPrinterID substitution and
// layer-height exactness guard the voxel grid uses so every consumer (voxel
// sizing, derived shell thickness, the emitted 3MF) agrees on one profile.
//
// ok=false means no exact match exists — unknown printer, unknown nozzle, no
// process profiles, or the closest process's layer height is off-grid by more
// than 0.001mm; on that off-grid miss it emits the deduped warning. The
// returned printerID is always the effective one (DefaultPrinterID substituted
// for an empty opts.Printer), and n/proc are populated as far as resolution
// got so callers can inspect partial results.
func resolveProcessProfile(opts Options) (printerID string, n *export3mf.Nozzle, proc *export3mf.ProcessProfile, ok bool) {
	printerID = opts.Printer
	if printerID == "" {
		printerID = export3mf.DefaultPrinterID
	}
	p := export3mf.FindPrinter(printerID)
	if p == nil {
		return printerID, nil, nil, false
	}
	n = p.FindNozzleByDiameter(opts.NozzleDiameter)
	if n == nil {
		return printerID, nil, nil, false
	}
	proc = n.ClosestProcess(opts.LayerHeight)
	if proc == nil {
		return printerID, n, nil, false
	}
	const layerHeightEpsilon = 0.001
	if math.Abs(float64(proc.LayerHeight-opts.LayerHeight)) > layerHeightEpsilon {
		// stageFnv derives cache keys many times per run; dedup the warning
		// per (printer, nozzle, layer height) so one off-grid layer height
		// doesn't spam the log.
		warnKey := offGridWarnKey{
			printerID:   printerID,
			nozzle:      opts.NozzleDiameter,
			layerHeight: opts.LayerHeight,
		}
		if _, alreadyWarned := offGridWarned.LoadOrStore(warnKey, struct{}{}); !alreadyWarned {
			plog.Printf("resolveProcessProfile: %s nozzle %.2f has no exact process for layer height %.3f mm "+
				"(closest is %.3f mm); falling back to nozzle×scale voxel sizes",
				printerID, opts.NozzleDiameter, opts.LayerHeight, proc.LayerHeight)
		}
		return printerID, n, proc, false
	}
	return printerID, n, proc, true
}

// warnOffGridLayerHeight surfaces the off-grid layer-height substitution.
// A layer height no process profile offers doesn't stop the run: the voxel
// and slab grids are built at the REQUESTED height, while export3mf merges
// the closest process profile into the exported project_settings.config. The
// slicer therefore prints at one height and every color band was placed for
// another. The substitution is deliberate — this only makes it visible
// outside the log, where a GUI user can see it.
//
// proc != nil with ok == false is exactly the off-grid case: the other
// ok == false returns (unknown printer, unknown nozzle, empty process list)
// leave proc nil and have no closest height to report.
func warnOffGridLayerHeight(tracker progress.Tracker, opts Options) {
	printerID, _, proc, ok := resolveProcessProfile(opts)
	if ok || proc == nil {
		return
	}
	tracker.Warn(progress.WarnKindGeneric, fmt.Sprintf(
		"layer height %.3f mm has no process profile for %s with a %.2f mm nozzle: the exported "+
			"profile slices at %.3f mm while the geometry is built at %.3f mm, so color bands will "+
			"straddle printed layers — pick a supported layer height or accept the mismatch",
		opts.LayerHeight, printerID, opts.NozzleDiameter, proc.LayerHeight, opts.LayerHeight))
}

// voxelCellSizes resolves the voxel grid dimensions for a pipeline
// run. Reads them from the matched OrcaSlicer process profile
// (printer × nozzle × layer-height) so the voxel grid lines up with
// what the slicer will actually extrude:
//
//   - Layer0XY = process.InitialLayerLineWidth (e.g. 0.5mm for a
//     0.4 nozzle on Snapmaker / Prusa / Bambu profiles).
//   - UpperXY  = process.LineWidth             (e.g. 0.42mm on most;
//     0.45mm on Prusa XL).
//   - Layer0Z  = process.InitialLayerPrintHeight (e.g. 0.25mm on
//     Snapmaker U1 with a 0.20mm nominal layer; 0.20mm everywhere
//     else).
//   - UpperZ   = opts.LayerHeight (also matches process.LayerHeight
//     when the user picks one of the dropdown values).
//
// Falls back to the legacy nozzle×constant approximations from
// squarevoxel (Layer0CellScale / UpperCellScale) when the printer ID
// is empty, the registry doesn't recognize it, the nozzle isn't
// listed, the process entry is missing the field, or the requested
// LayerHeight isn't one of the registry's process slots (within
// 0.001mm). That last guard matters: ClosestProcess always returns
// *something* for a non-empty list, so without an exactness check
// requesting LayerHeight=0.15 on a printer with only 0.20/0.30 slots
// would silently pick 0.20's line_width. Falling back to
// nozzle×constant in that case is more honest than a stale slot's
// settings, and a plog warning makes the divergence diagnosable.
// In fallback mode Layer0Z = UpperZ = opts.LayerHeight so the grid
// stays uniform — there's no slicer setting available to derive a
// taller first-layer height from.
func voxelCellSizes(opts Options) voxelCells {
	// Resolve the unscaled minimum-feature-size base from the printer
	// profile (or nozzle fallback), then multiply by the user-facing
	// XY scale knobs. Two-step split so future early returns in the
	// base resolver can't accidentally bypass the scales.
	cells := voxelCellSizesBase(opts)
	layer0Scale := opts.Layer0AdhesionXYScale
	if layer0Scale <= 0 {
		layer0Scale = 1
	}
	upperScale := opts.UpperLayerXYScale
	if upperScale <= 0 {
		upperScale = 1
	}
	cells.Layer0XY *= layer0Scale
	cells.UpperXY *= upperScale
	return cells
}

// voxelCellSizesBase resolves the unscaled minimum-feature sizes:
// printer-profile InitialLayerLineWidth / LineWidth when a profile
// matches, else the bare nozzle diameter. Caller (voxelCellSizes)
// applies the XY scale multipliers on top.
func voxelCellSizesBase(opts Options) (cells voxelCells) {
	cells = voxelCells{
		Layer0XY: opts.NozzleDiameter,
		UpperXY:  opts.NozzleDiameter,
		Layer0Z:  opts.LayerHeight,
		UpperZ:   opts.LayerHeight,
	}
	// Match the export side's printer-default behavior (export3mf.go
	// substitutes DefaultPrinterID for an empty PrinterID), so the
	// voxel grid agrees with what the emitted 3MF claims to be.
	// Without this, a CLI run without --printer voxelizes against
	// nozzle×constant but exports as snapmaker_u1. resolveProcessProfile
	// handles the substitution and the off-grid layer-height guard.
	_, _, proc, ok := resolveProcessProfile(opts)
	if !ok {
		return cells
	}
	if proc.InitialLayerLineWidth > 0 {
		cells.Layer0XY = proc.InitialLayerLineWidth
	}
	if proc.LineWidth > 0 {
		cells.UpperXY = proc.LineWidth
	}
	if proc.InitialLayerPrintHeight > 0 {
		cells.Layer0Z = proc.InitialLayerPrintHeight
	}
	// UpperZ stays at opts.LayerHeight — that's the user-facing
	// "layer height" knob, identical to proc.LayerHeight after the
	// 0.001mm exactness check above.
	return cells
}

// applyBaseColorOverride sets the base color for all untextured faces to the
// given hex color (e.g. "#FF0000"). If no NoTextureMask exists (all faces are
// untextured, as in STL files), all faces are updated.
func applyBaseColorOverride(model *loader.LoadedModel, hexColor string) {
	hex := strings.TrimPrefix(hexColor, "#")
	if len(hex) != 6 {
		log.Printf("Warning: ignoring invalid base color %q (expected 6-digit hex like #FF0000)", hexColor)
		return
	}
	v, err := strconv.ParseUint(hex, 16, 32)
	if err != nil {
		log.Printf("Warning: ignoring invalid base color %q: %v", hexColor, err)
		return
	}
	rgba := [4]uint8{uint8(v >> 16), uint8(v >> 8), uint8(v), 255}

	for i := range model.FaceBaseColor {
		if model.NoTextureMask == nil || model.NoTextureMask[i] {
			model.FaceBaseColor[i] = rgba
		}
	}
}

// applyBaseColor returns a loadOutput whose ColorModel.FaceBaseColor carries
// the base-color override active in opts: reset from the pristine parse output,
// then re-baked (also rebuilding BaseColorAtlas), so the input-mesh re-emit in
// Run reflects the new colors. Idempotent — when the applied state already
// matches opts it returns lo unchanged.
//
// Two override sources are supported, mutually exclusive at apply time:
//   - opts.BaseColorMaterialX (with TileMM): per-face centroid sample of the
//     procedural graph, baked into FaceBaseColor for the preview. The
//     voxelizer also samples per-voxel via the same graph for higher
//     fidelity (see cache.baseColorOverride). MaterialX takes precedence
//     when both are set.
//   - opts.BaseColor: legacy uniform hex override.
//
// Copy-on-write, NOT in-place. lo is whatever the Load stage handed the
// driver, and on a cache miss that same pointer is already queued with
// cache.set — its encoder goroutine walks ColorModel.FaceBaseColor on a
// background goroutine. Recoloring those elements in place was both a data
// race and a source of nondeterministic blobs (part pre-bake, part post-bake
// colors, depending on how far the encoder had got). So the bake goes into a
// fresh loadOutput + ColorModel header + FaceBaseColor slice, leaving the
// encoder's view frozen at the pre-override state; the driver (runAfter)
// re-memoizes the replacement, so later same-run resolves see the baked one.
// Geometry slices are shared, and the Model/ColorModel aliasing (see
// loadoutput_persist.go) is preserved.
//
// The blob therefore always holds the PRE-override colors, which is exactly
// what its readers assume: they re-apply the override themselves.
//
// Restoring pristine FaceBaseColor: we fetch the parse output whenever
// FaceBaseColor might not be pristine — either an override was previously
// applied this run, or lo was decoded from disk (markersValid false), where a
// baked FaceBaseColor can hide behind pristine-looking markers. A fresh,
// never-overridden load skips the lookup. The parse blob is normally served
// from the disk cache, but the disk sweep can evict it independently of the
// load blob (cost/size-scored eviction targets big, cheap-to-recompute blobs,
// and parse is exactly that), so when getParse misses we recompute it on
// demand via parse() rather than assuming it must still be on disk.
func applyBaseColor(ctx context.Context, cache *StageCache, lo *loadOutput, opts Options, tracker progress.Tracker, parse func() (*loader.LoadedModel, error)) (*loadOutput, error) {
	// markersValid is false for any disk-decoded loadOutput (the markers
	// are unexported, so gob can't persist them — they always decode to the
	// zero/pristine value even when FaceBaseColor was baked by an override
	// before encoding). Treat the markers as trustworthy only when the
	// loadOutput was built fresh this run; otherwise force a full reset from
	// the parse cache below so a baked-but-pristine-looking blob can't leak
	// a texture remnant into a subsequent no-override ("solid") run.
	tupleMatches := lo.markersValid &&
		lo.appliedBaseColor == opts.BaseColor &&
		lo.appliedBaseColorMaterialX == opts.BaseColorMaterialX &&
		lo.appliedBaseColorMaterialXTileMM == opts.BaseColorMaterialXTileMM &&
		lo.appliedBaseColorMaterialXTriplanarSharpness == opts.BaseColorMaterialXTriplanarSharpness
	// Also invalidate when the atlas bake is missing but should be
	// present — e.g. a disk-cached loadOutput from a prior version
	// that pre-dates this field. Without this, the tuple matches and
	// we'd silently keep serving a nil atlas.
	bakeMissing := opts.BaseColorMaterialX != "" && lo.BaseColorAtlas == nil
	if tupleMatches && !bakeMissing {
		return lo, nil
	}
	// Copy-on-write from here down: `out` is the replacement the driver
	// adopts, and lo (possibly mid-encode on the cache.set goroutine) is
	// only read.
	out := cloneForBaseColorBake(lo)
	pristine := lo.markersValid && lo.appliedBaseColor == "" && lo.appliedBaseColorMaterialX == ""
	if !pristine {
		raw := cache.getParse(opts)
		if raw == nil {
			// The parse blob was evicted by the disk sweep. Re-resolve
			// Parse to recompute (and re-store) it rather than panic.
			var err error
			if raw, err = parse(); err != nil {
				return nil, fmt.Errorf("restoring pristine base color: %w", err)
			}
		}
		copy(out.ColorModel.FaceBaseColor, raw.FaceBaseColor)
	}
	out.BaseColorAtlas = nil
	switch {
	case opts.BaseColorMaterialX != "":
		// Build the override once and reuse it across both models.
		// The expensive parts (XML parse + image decode) are memoized
		// on StageCache so the Voxelize stage's per-voxel sampler
		// reuses the same compiled graph; the warning on parse error
		// is also deduped inside baseColorOverride.
		override, err := cache.baseColorOverride(
			opts.BaseColorMaterialX,
			opts.BaseColorMaterialXTileMM,
			opts.BaseColorMaterialXTriplanarSharpness,
			tracker,
		)
		if err == nil && override != nil {
			bakeMaterialXBaseColor(out.ColorModel, override)
			// Per-triangle atlas bake for the input preview. Each
			// face's patch dims (W × H) come from a 2D tier
			// classification (longest-edge bbox extent × third-
			// vertex perpendicular distance), so the total sample
			// count varies with mesh shape. Pre-classify once for
			// an accurate progress total — the work is negligible
			// (< 50 ms even for 226k faces) compared to the bake.
			totalSamples := 0
			for fi := range out.ColorModel.Faces {
				lay := computeFaceLayout(out.ColorModel, fi)
				totalSamples += baseColorAtlasTierSizes[lay.WT] * baseColorAtlasTierSizes[lay.HT]
			}
			stage := progress.BeginStage(tracker, "Baking MaterialX preview", true, totalSamples)
			atlas, atlasErr := bakeMaterialXAtlas(ctx, out.ColorModel, override, stage.Progress)
			stage.Done()
			switch {
			case atlasErr != nil && ctx.Err() != nil:
				// Cancelled mid-bake: the run is being torn down; a
				// warning banner would outlive it and mislead.
			case atlasErr != nil:
				tracker.Warn(progress.WarnKindMaterialXBaseColor, fmt.Sprintf("MaterialX preview atlas: %v", atlasErr))
			default:
				out.BaseColorAtlas = atlas
			}
		}
		_ = err // baseColorOverride already routed the warning through tracker.
	case opts.BaseColor != "":
		applyBaseColorOverride(out.ColorModel, opts.BaseColor)
	}
	out.appliedBaseColor = opts.BaseColor
	out.appliedBaseColorMaterialX = opts.BaseColorMaterialX
	out.appliedBaseColorMaterialXTileMM = opts.BaseColorMaterialXTileMM
	out.appliedBaseColorMaterialXTriplanarSharpness = opts.BaseColorMaterialXTriplanarSharpness
	// FaceBaseColor and the markers above now agree (this in-memory object
	// is never handed to the encoder), so later same-run calls can trust the
	// fast path.
	out.markersValid = true
	return out, nil
}

// cloneForBaseColorBake returns a copy of lo that applyBaseColor can
// recolor without disturbing lo: a fresh loadOutput header, a fresh
// ColorModel header, and a fresh FaceBaseColor array. Everything else
// (geometry, UVs, textures, masks) is shared — the bake only ever
// rewrites per-face base colors.
//
// The Model/ColorModel aliasing that loadOutput's gob codec preserves is
// carried over: when the two aliased on entry, they alias the clone's
// ColorModel on exit. When alpha-wrap/FWN made them distinct, Model is
// pure geometry and is shared as-is.
func cloneForBaseColorBake(lo *loadOutput) *loadOutput {
	out := *lo
	cm := *lo.ColorModel
	cm.FaceBaseColor = append([][4]uint8(nil), lo.ColorModel.FaceBaseColor...)
	out.ColorModel = &cm
	if lo.Model == lo.ColorModel {
		out.Model = &cm
	}
	return &out
}

// bakeMaterialXBaseColor evaluates the procedural at every untextured
// face's centroid (in original-mesh coords) and writes the result into
// model.FaceBaseColor. Mirrors applyBaseColorOverride's NoTextureMask
// gating. Centroid sampling is a preview-fidelity approximation; the
// voxelizer separately samples per-voxel for the actual print colors.
func bakeMaterialXBaseColor(model *loader.LoadedModel, override voxel.BaseColorOverride) {
	for i := range model.FaceBaseColor {
		if model.NoTextureMask != nil && !model.NoTextureMask[i] {
			continue
		}
		f := model.Faces[i]
		v0 := model.Vertices[f[0]]
		v1 := model.Vertices[f[1]]
		v2 := model.Vertices[f[2]]
		centroid := [3]float32{
			(v0[0] + v1[0] + v2[0]) / 3,
			(v0[1] + v1[1] + v2[1]) / 3,
			(v0[2] + v1[2] + v2[2]) / 3,
		}
		rgb := override.SampleBaseColor(voxel.BaseColorContext{
			Pos:    centroid,
			Normal: voxel.FaceNormal(i, model),
		})
		model.FaceBaseColor[i] = [4]uint8{rgb[0], rgb[1], rgb[2], 255}
	}
}

// warnUnavailableInventory surfaces an inventory collection that the settings
// named but this machine doesn't have (see Options.InventoryUnavailable): the
// palette stage then runs on the locked colors alone. The CLI prints the same
// notice at settings-load time; this is what reaches the GUI. Silent when
// another inventory source took over, since then nothing is degraded.
func warnUnavailableInventory(tracker progress.Tracker, opts Options) {
	if !opts.InventoryUnavailable || opts.InventoryFile != "" || len(opts.InventoryColors) > 0 {
		return
	}
	tracker.Warn(progress.WarnKindGeneric, fmt.Sprintf(
		"inventory collection %q not found; selecting from locked palette colors only",
		opts.InventoryCollection))
}

func buildPaletteConfig(opts Options) (voxel.PaletteConfig, error) {
	var pcfg voxel.PaletteConfig
	pcfg.NumColors = opts.NumColors
	if pcfg.NumColors <= 0 {
		pcfg.NumColors = 4
	}

	// Parse locked colors. Labels are managed by the frontend and not
	// included in LockedColors, so locked entries have empty labels here.
	if len(opts.LockedColors) > 0 {
		colors, err := palette.ParsePalette(opts.LockedColors)
		if err != nil {
			return pcfg, err
		}
		pcfg.Locked = make([]palette.InventoryEntry, len(colors))
		for i, c := range colors {
			pcfg.Locked[i] = palette.InventoryEntry{Color: c, TD: tdAt(opts.LockedTDs, i)}
		}
	}
	if len(pcfg.Locked) > pcfg.NumColors {
		return pcfg, fmt.Errorf("locked %d colors but only %d total requested", len(pcfg.Locked), pcfg.NumColors)
	}

	// TD context for effective-color inventory selection. SelectFromInventory
	// downgrades to nominal scoring when TDs are uniform or all-opaque, so
	// passing it unconditionally (Enabled = HonorTD) is safe. ShellThicknessMM
	// is resolved for any HonorTD run in resolveShellThickness.
	selEll, selKappa := simNeighborParams(opts.LayerHeight)
	pcfg.TD = palette.TDParams{
		Enabled:          opts.HonorTD,
		LayerHeightMM:    opts.LayerHeight,
		ShellThicknessMM: opts.ShellThicknessMM,
		NeighborPathMM:   selEll,
		Kappa:            float32(selKappa),
	}

	switch {
	case opts.InventoryFile != "":
		inv, err := palette.ParseInventoryFile(opts.InventoryFile)
		if err != nil {
			return pcfg, err
		}
		pcfg.Inventory = inv
	case len(opts.InventoryColors) > 0:
		for i, c := range opts.InventoryColors {
			label := ""
			if i < len(opts.InventoryLabels) {
				label = opts.InventoryLabels[i]
			}
			pcfg.Inventory = append(pcfg.Inventory, palette.InventoryEntry{Color: c, Label: label, TD: tdAt(opts.InventoryTDs, i)})
		}
	case opts.InventoryUnavailable:
		// The user named an inventory collection this machine doesn't have.
		// Leave the inventory empty: the built-in default set below would
		// fill the free slots with filaments the user doesn't own, which is
		// indistinguishable from a healthy run in the exported 3MF. The
		// pipeline consumer (runPalette) drops the unfillable slots and warns.
		pcfg.Inventory = nil
	default:
		// Default: select from built-in color set.
		defaultColors := []string{"cyan", "magenta", "yellow", "black", "white", "red", "green", "blue"}
		for _, name := range defaultColors {
			rgb, _ := palette.ParsePalette([]string{name})
			pcfg.Inventory = append(pcfg.Inventory, palette.InventoryEntry{Color: rgb[0], Label: name, TD: palette.DefaultTD})
		}
	}
	return pcfg, nil
}

// tdAt returns the transmission distance at index i from a TD slice parallel
// to a color slice, falling back to the opaque default when the slice is
// short or the value is unset (<= 0). This keeps TD optional in the payload:
// an older client that omits it gets opaque filaments and unchanged output.
func tdAt(tds []float32, i int) float32 {
	if i < len(tds) && tds[i] > 0 {
		return tds[i]
	}
	return palette.DefaultTD
}

func modelExtents(model *loader.LoadedModel) [3]float32 {
	minV, maxV := model.Vertices[0], model.Vertices[0]
	for _, v := range model.Vertices[1:] {
		for i := 0; i < 3; i++ {
			if v[i] < minV[i] {
				minV[i] = v[i]
			}
			if v[i] > maxV[i] {
				maxV[i] = v[i]
			}
		}
	}
	return [3]float32{maxV[0] - minV[0], maxV[1] - minV[1], maxV[2] - minV[2]}
}

// modelBBox returns the axis-aligned bounding box of the model's
// vertices. A vertex-less model yields zero corners. Used to size the
// Split UI's per-axis offset slider.
func modelBBox(model *loader.LoadedModel) (bboxMin, bboxMax [3]float32) {
	if len(model.Vertices) == 0 {
		return bboxMin, bboxMax
	}
	bboxMin, bboxMax = model.Vertices[0], model.Vertices[0]
	for _, v := range model.Vertices[1:] {
		for i := 0; i < 3; i++ {
			if v[i] < bboxMin[i] {
				bboxMin[i] = v[i]
			}
			if v[i] > bboxMax[i] {
				bboxMax[i] = v[i]
			}
		}
	}
	return bboxMin, bboxMax
}

func modelMaxExtent(model *loader.LoadedModel) float32 {
	ex := modelExtents(model)
	m := ex[0]
	if ex[1] > m {
		m = ex[1]
	}
	if ex[2] > m {
		m = ex[2]
	}
	return m
}

func normalizeZ(model *loader.LoadedModel) {
	if len(model.Vertices) == 0 {
		return
	}
	minZ := model.Vertices[0][2]
	for _, v := range model.Vertices[1:] {
		if v[2] < minZ {
			minZ = v[2]
		}
	}
	if minZ != 0 {
		for i := range model.Vertices {
			model.Vertices[i][2] -= minZ
		}
	}
}

func printStats(assignments []int32, paletteRGB [][3]uint8) {
	plog.Println("  Face counts per material:")
	for i, p := range paletteRGB {
		hexColor := fmt.Sprintf("#%02X%02X%02X", p[0], p[1], p[2])
		count := 0
		for _, a := range assignments {
			if int(a) == i {
				count++
			}
		}
		plog.Printf("    [%d] %s: %d faces", i, hexColor, count)
	}
}
