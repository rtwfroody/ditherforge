package pipeline

import (
	"context"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rtwfroody/ditherforge/internal/alphawrap"
	"github.com/rtwfroody/ditherforge/internal/cellslicer"
	"github.com/rtwfroody/ditherforge/internal/export3mf"
	"github.com/rtwfroody/ditherforge/internal/fwnrepair"
	"github.com/rtwfroody/ditherforge/internal/loader"
	"github.com/rtwfroody/ditherforge/internal/palette"
	"github.com/rtwfroody/ditherforge/internal/plog"
	"github.com/rtwfroody/ditherforge/internal/progress"
	"github.com/rtwfroody/ditherforge/internal/split"
	"github.com/rtwfroody/ditherforge/internal/voxel"
)

// debugHoles is read once at init from DITHERFORGE_HOLE_REPORT —
// matches the cellslicer package's identically-named flag. Used to
// gate the reportHolesIfEnabled call below.
var debugHoles = os.Getenv("DITHERFORGE_HOLE_REPORT") != ""

// debugOverlap is read once at init from DITHERFORGE_OVERLAP_REPORT.
// When set, the per-slab phase checks each slab's cells for overlapping
// polygons (a partition bug) and logs any it finds. No-op when unset.
var debugOverlap = os.Getenv("DITHERFORGE_OVERLAP_REPORT") != ""

// debugFlips is read once at init from DITHERFORGE_FLIP_REPORT. When set,
// runClip compares every clip-output face normal against the nearest
// source-surface normal (in the same bed-space frame, per half) and logs
// how many output faces are inverted, bucketed by orientation — the
// white-holes diagnostic. No-op when unset.
var debugFlips = os.Getenv("DITHERFORGE_FLIP_REPORT") != ""

// debugCover (DITHERFORGE_COVER_REPORT) logs, per slab, the coverTarget
// area vs the summed cell-footprint area, surfacing slabs where the cells
// under-tile the cover target (the white-holes coverage probe). No-op off.
var debugCover = os.Getenv("DITHERFORGE_COVER_REPORT") != ""

func maxf64(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// polyArea2D returns the absolute shoelace area of an XY polygon.
func polyArea2D(pts []cellslicer.Point2) float64 {
	n := len(pts)
	if n < 3 {
		return 0
	}
	var s float64
	for i := 0; i < n; i++ {
		j := (i + 1) % n
		s += float64(pts[i][0])*float64(pts[j][1]) - float64(pts[j][0])*float64(pts[i][1])
	}
	if s < 0 {
		s = -s
	}
	return s * 0.5
}

// footprintArea returns the net area of a Footprint (outer loops minus holes).
func footprintArea(fp *cellslicer.Footprint) float64 {
	if fp == nil {
		return 0
	}
	var a float64
	for i := range fp.Loops {
		la := polyArea2D(fp.Loops[i].Points)
		if fp.Loops[i].IsHole {
			a -= la
		} else {
			a += la
		}
	}
	return a
}

// debugHoleProbe (DITHERFORGE_HOLE_PROBE) is the white-holes ground-truth
// probe. For the slabs that drop the most footprint (Footprint −
// CoverTarget), it samples the dropped region and, for each sample, casts a
// vertical ray against the source geom to decide whether the TOPMOST surface
// over that XY lies inside this slab (an exposed cap we wrongly dropped — a
// real bug) or above it (genuinely buried — a correct drop). It also reports
// footprint membership (cap/surface/interior/neighborBoth) so the mechanism
// is pinned, not guessed. No-op when unset.
var debugHoleProbe = os.Getenv("DITHERFORGE_HOLE_PROBE") != ""

// zAtXYTri returns the triangle's Z at (x,y) and whether (x,y) lies inside the
// triangle's XY projection (small negative bary tolerance for edge hits).
func zAtXYTri(a, b, c [3]float32, x, y float32) (float32, bool) {
	d := (b[1]-c[1])*(a[0]-c[0]) + (c[0]-b[0])*(a[1]-c[1])
	if d > -1e-12 && d < 1e-12 {
		return 0, false
	}
	l1 := ((b[1]-c[1])*(x-c[0]) + (c[0]-b[0])*(y-c[1])) / d
	l2 := ((c[1]-a[1])*(x-c[0]) + (a[0]-c[0])*(y-c[1])) / d
	l3 := 1 - l1 - l2
	const eps = -1e-4
	if l1 < eps || l2 < eps || l3 < eps {
		return 0, false
	}
	return l1*a[2] + l2*b[2] + l3*c[2], true
}

// probeSurfaceBeyondFootprint tests the (a2) white-hole hypothesis: that the
// up-facing top-cap SOURCE surface projects, in places, OUTSIDE the slab
// footprint — so no cell/contour/clip covers it and it reads as a hole. For
// each slab it samples the up-facing in-band source surface and counts how
// much falls outside footprints[i] (= capFps[i] ∪ surfaceFps[i]), and of
// that, how much is the TOPMOST (exposed) surface — the part that actually
// becomes a visible hole. Gated by DITHERFORGE_HOLE_PROBE.
func probeSurfaceBeyondFootprint(geom *loader.LoadedModel, planes []float32, capFps, surfaceFps []*cellslicer.Footprint, halfIdx int) {
	if !debugHoleProbe || geom == nil || len(geom.Faces) == 0 {
		return
	}
	nSlabs := len(planes) - 1
	si := voxel.NewSpatialIndex(geom, 2.0)
	// Combined per-slab footprint (what the partition actually tiles), built
	// lazily and cached.
	fp := make([]*cellslicer.Footprint, nSlabs)
	fpBuilt := make([]bool, nSlabs)
	getFp := func(i int) *cellslicer.Footprint {
		if !fpBuilt[i] {
			var cf, sf *cellslicer.Footprint
			if capFps != nil && i < len(capFps) {
				cf = capFps[i]
			}
			if surfaceFps != nil && i < len(surfaceFps) {
				sf = surfaceFps[i]
			}
			fp[i] = cellslicer.FootprintUnion(cf, sf)
			fpBuilt[i] = true
		}
		return fp[i]
	}

	type row struct {
		i                          int
		nUp, nOutFp, nOutFpTop     int
		areaUp, areaOut, areaOutTp float64
	}
	rows := make([]row, nSlabs)
	for i := range rows {
		rows[i].i = i
	}
	const step = float32(0.04) // mm sampling pitch over each up-facing triangle
	px2 := float64(step) * float64(step)
	for ti := range geom.Faces {
		f := geom.Faces[ti]
		a, b, c := geom.Vertices[f[0]], geom.Vertices[f[1]], geom.Vertices[f[2]]
		n := flipTriNormal(a, b, c)
		nl := float32(math.Sqrt(float64(flipDot3(n, n))))
		if nl <= 1e-12 || n[2]/nl <= 0 { // not up-facing
			continue
		}
		minX := minf32t(a[0], b[0], c[0])
		maxX := maxf32t(a[0], b[0], c[0])
		minY := minf32t(a[1], b[1], c[1])
		maxY := maxf32t(a[1], b[1], c[1])
		for y := minY; y <= maxY; y += step {
			for x := minX; x <= maxX; x += step {
				z, in := zAtXYTri(a, b, c, x, y)
				if !in {
					continue
				}
				i := slabIndexForZf(planes, z)
				if i < 0 || i >= nSlabs {
					continue
				}
				rows[i].nUp++
				rows[i].areaUp += px2
				inFp := false
				if g := getFp(i); g != nil {
					inFp = g.Contains(x, y)
				}
				if inFp {
					continue
				}
				rows[i].nOutFp++
				rows[i].areaOut += px2
				// Is this sample the TOPMOST source surface here (exposed)?
				topZ := float32(-1e30)
				for _, tj := range si.Candidates(x, y) {
					ff := geom.Faces[tj]
					za, zb, zc := geom.Vertices[ff[0]], geom.Vertices[ff[1]], geom.Vertices[ff[2]]
					zz, okz := zAtXYTri(za, zb, zc, x, y)
					if okz && zz > topZ {
						topZ = zz
					}
				}
				if z >= topZ-1e-3 {
					rows[i].nOutFpTop++
					rows[i].areaOutTp += px2
				}
			}
		}
	}
	sort.Slice(rows, func(a, b int) bool { return rows[a].nOutFpTop > rows[b].nOutFpTop })
	var totUp, totOut, totTop int
	var aUp, aOut, aTop float64
	for _, r := range rows {
		totUp += r.nUp
		totOut += r.nOutFp
		totTop += r.nOutFpTop
		aUp += r.areaUp
		aOut += r.areaOut
		aTop += r.areaOutTp
	}
	plog.Printf("  [surf-beyond-fp half %d] up-facing in-band surface: %d samp (%.1f mm²); OUTSIDE footprint=%d (%.2f mm²); of those TOPMOST/exposed=%d (%.3f mm²) → hole-causing cap beyond footprint",
		halfIdx, totUp, aUp, totOut, aOut, totTop, aTop)
	for k := 0; k < len(rows) && k < 10; k++ {
		r := rows[k]
		if r.nOutFpTop == 0 {
			break
		}
		plog.Printf("    slab %d Z=[%.2f..%.2f]: up=%d outFp=%d topmost-outFp=%d (%.4f mm²)",
			r.i, planes[r.i], planes[r.i+1], r.nUp, r.nOutFp, r.nOutFpTop, r.areaOutTp)
	}
}

// probeHolesIfEnabled implements the DITHERFORGE_HOLE_PROBE diagnostic. See
// debugHoleProbe. capFps/surfaceFps/interiorFps are this half's per-slab
// footprints (any may be nil or carry nil entries).
func probeHolesIfEnabled(slabs []cellslicer.Slab, geom *loader.LoadedModel, planes []float32, capFps, surfaceFps, interiorFps []*cellslicer.Footprint, halfIdx int) {
	if !debugHoleProbe || geom == nil || len(geom.Faces) == 0 {
		return
	}
	nSlabs := len(slabs)
	si := voxel.NewSpatialIndex(geom, 2.0)

	// Per-slab probe of the dropped region (Footprint − CoverTarget). The
	// dropped area is dominated by genuinely-buried body interior (correct,
	// surface-only tiling), so we DON'T rank by area; we ray-cast each
	// sample and rank by EXPOSED count — samples whose topmost source
	// surface lies within this slab (a cap we wrongly dropped = the holes).
	type srow struct {
		i                                      int
		dropArea                               float64
		nSamp, nExposed, nUp, nBuried, nNoGeom int
		nInCap, nInSurf, nInInt, nInBoth       int
		// Of the exposed (wrongly-dropped) samples, classify the topmost
		// source triangle that produced them: is it near-horizontal
		// (|nz|>0.9, the interiorFps gate) and does it span a slab plane
		// (its zMin/zMax in different slabs, the interiorFps ks!=ke reject)?
		nExpHoriz, nExpSpan int
		sumExpAbsNz         float64
	}
	var rows []srow
	for i := 0; i < nSlabs; i++ {
		drop := cellslicer.FootprintDifference(slabs[i].Footprint, slabs[i].CoverTarget)
		dropA := footprintArea(drop)
		if dropA <= 1e-3 {
			continue
		}
		minX, minY, maxX, maxY, ok := drop.Bounds()
		if !ok {
			continue
		}
		zb, zt := planes[i], planes[i+1]
		thick := zt - zb
		// Cap the grid so giant body-interior regions stay cheap (~≤50²);
		// small hole regions still get dense coverage.
		dx, dy := float64(maxX-minX), float64(maxY-minY)
		maxDim := math.Max(dx, dy)
		step := float32(math.Max(float64(thick*2), maxDim/50))
		if step <= 0 {
			step = 0.1
		}
		var fpBelow, fpAbove *cellslicer.Footprint
		if i > 0 && capFps != nil {
			fpBelow = capFps[i-1]
		}
		if i+1 < nSlabs && capFps != nil {
			fpAbove = capFps[i+1]
		}
		neighborBoth := cellslicer.FootprintIntersect(fpBelow, fpAbove)
		var sfp, ifp, capFp *cellslicer.Footprint
		if surfaceFps != nil && i < len(surfaceFps) {
			sfp = surfaceFps[i]
		}
		if interiorFps != nil && i < len(interiorFps) {
			ifp = interiorFps[i]
		}
		if capFps != nil && i < len(capFps) {
			capFp = capFps[i]
		}
		row := srow{i: i, dropArea: dropA}
		for y := minY; y <= maxY; y += step {
			for x := minX; x <= maxX; x += step {
				if !drop.Contains(x, y) {
					continue
				}
				row.nSamp++
				if capFp != nil && capFp.Contains(x, y) {
					row.nInCap++
				}
				if sfp != nil && sfp.Contains(x, y) {
					row.nInSurf++
				}
				if ifp != nil && ifp.Contains(x, y) {
					row.nInInt++
				}
				if neighborBoth != nil && neighborBoth.Contains(x, y) {
					row.nInBoth++
				}
				// Topmost source surface over (x,y), with the producing
				// triangle's normal-z and its own Z extent (for the gate test).
				topZ := float32(-1e30)
				var topNz, topTriZMin, topTriZMax float32
				hit := false
				for _, ti := range si.Candidates(x, y) {
					f := geom.Faces[ti]
					a, b, c := geom.Vertices[f[0]], geom.Vertices[f[1]], geom.Vertices[f[2]]
					z, in := zAtXYTri(a, b, c, x, y)
					if !in {
						continue
					}
					if z > topZ {
						topZ = z
						n := flipTriNormal(a, b, c)
						nl := float32(math.Sqrt(float64(flipDot3(n, n))))
						if nl > 1e-12 {
							topNz = n[2] / nl
						}
						topTriZMin = minf32t(a[2], b[2], c[2])
						topTriZMax = maxf32t(a[2], b[2], c[2])
						hit = true
					}
				}
				if !hit {
					row.nNoGeom++
					continue
				}
				// Strict attribution: the topmost source surface over (x,y) is
				// EXPOSED in THIS slab iff its own slab index equals i. No tol —
				// a cap at Z just above zt belongs to the next slab, not here.
				if slabIndexForZf(planes, topZ) == i {
					row.nExposed++ // a cap that lives in this slab, yet dropped
					if topNz > 0 {
						row.nUp++
					}
					absNz := topNz
					if absNz < 0 {
						absNz = -absNz
					}
					row.sumExpAbsNz += float64(absNz)
					if absNz > 0.9 {
						row.nExpHoriz++ // would pass nearHorizontal (interiorFps gate)
					}
					// Does the producing triangle straddle a slab plane? (the
					// interiorFps ks!=ke reject; spanning ⇒ goes to surfaceFps).
					if slabIndexForZf(planes, topTriZMin) != slabIndexForZf(planes, topTriZMax) {
						row.nExpSpan++
					}
				} else if topZ > zt {
					row.nBuried++ // real solid above this slab → correctly dropped
				}
			}
		}
		rows = append(rows, row)
	}
	// Rank by EXPOSED (wrongly-dropped cap) count — that's where the holes are.
	sort.Slice(rows, func(a, b int) bool { return rows[a].nExposed > rows[b].nExposed })
	var totExposed int
	for _, r := range rows {
		totExposed += r.nExposed
	}
	plog.Printf("  [hole-probe half %d] %d slabs drop footprint; Σexposed(wrongly-dropped cap) samples=%d; top by exposed:",
		halfIdx, len(rows), totExposed)
	for k := 0; k < len(rows) && k < 14; k++ {
		r := rows[k]
		if r.nExposed == 0 && k >= 4 {
			break
		}
		meanNz := 0.0
		if r.nExposed > 0 {
			meanNz = r.sumExpAbsNz / float64(r.nExposed)
		}
		plog.Printf("    slab %d Z=[%.2f..%.2f] drop=%.2f mm²: samp=%d EXPOSED=%d (up %d) buried=%d noGeom=%d | inCap=%d inSurf=%d inInt=%d inBoth=%d | exp-tri: mean|nz|=%.3f horiz(|nz|>.9)=%d spansPlane=%d",
			r.i, planes[r.i], planes[r.i+1], r.dropArea, r.nSamp, r.nExposed, r.nUp, r.nBuried, r.nNoGeom,
			r.nInCap, r.nInSurf, r.nInInt, r.nInBoth, meanNz, r.nExpHoriz, r.nExpSpan)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func minf32t(a, b, c float32) float32 {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	return m
}

func maxf32t(a, b, c float32) float32 {
	m := a
	if b > m {
		m = b
	}
	if c > m {
		m = c
	}
	return m
}

// slabIndexForZf returns the slab index whose [planes[i],planes[i+1]) band
// contains z, or -1 if z is outside [planes[0],planes[last]]. Mirrors
// cellslicer.slabIndexForZ (unexported) for the hole probe.
func slabIndexForZf(planes []float32, z float32) int {
	if len(planes) < 2 || z < planes[0] || z > planes[len(planes)-1] {
		return -1
	}
	for i := 0; i+1 < len(planes); i++ {
		if z < planes[i+1] {
			return i
		}
	}
	return len(planes) - 2
}

// reportOverlapsIfEnabled, gated on DITHERFORGE_OVERLAP_REPORT, scans
// every slab for cells whose Outer polygons overlap (cells are supposed
// to tile the footprint sharing only edges). It logs a per-slab summary
// plus the worst offending pairs, so a layer with overlapping ring/hex
// cells shows up by slab index. minAreaMM2 is scaled per-slab from that
// slab's cellSize so shared-edge rounding noise is ignored.
func reportOverlapsIfEnabled(slabs []cellslicer.Slab, cellSizeForSlab func(int) float32) {
	if !debugOverlap {
		return
	}
	totalPairs, slabsWithOverlap := 0, 0
	for i := range slabs {
		cs := cellSizeForSlab(i)
		// Tolerance: 5% of a nominal cell area. Real overlaps (a skinny
		// ring cell laid over a neighbour) are a large fraction of a
		// cell; integer-grid rounding slivers along a shared edge are
		// far below this.
		minArea := 0.05 * cs * cs
		ov := cellslicer.DetectCellOverlaps(slabs[i].Cells, minArea)
		if len(ov) == 0 {
			continue
		}
		slabsWithOverlap++
		totalPairs += len(ov)
		var maxArea float32
		for _, o := range ov {
			if o.AreaMM2 > maxArea {
				maxArea = o.AreaMM2
			}
		}
		plog.Printf("  [overlap-report] slab %d (Z %.3f–%.3f, %d cells): %d overlapping pairs, worst %.4f mm² (tol %.4f)",
			slabs[i].Index, slabs[i].ZBot, slabs[i].ZTop, len(slabs[i].Cells), len(ov), maxArea, minArea)
		// Show up to the first few pairs for detail.
		const showN = 5
		for k, o := range ov {
			if k >= showN {
				plog.Printf("      … and %d more pairs", len(ov)-showN)
				break
			}
			plog.Printf("      cells %d(%s) ∩ %d(%s) = %.4f mm²",
				o.I, kindName(o.KindI), o.J, kindName(o.KindJ), o.AreaMM2)
		}
	}
	if totalPairs == 0 {
		plog.Printf("  [overlap-report] no overlapping cells in any of %d slabs", len(slabs))
	} else {
		plog.Printf("  [overlap-report] TOTAL: %d overlapping pairs across %d/%d slabs",
			totalPairs, slabsWithOverlap, len(slabs))
	}
}

func kindName(k cellslicer.CellKind) string {
	switch k {
	case cellslicer.KindRing:
		return "ring"
	case cellslicer.KindHex:
		return "hex"
	default:
		return "?"
	}
}

// reportHolesIfEnabled, gated on DITHERFORGE_HOLE_REPORT=1, runs
// voxel.CheckWatertight on a stage-output mesh and logs its boundary /
// non-manifold counts. Used to bisect at which pipeline stage holes
// appear that aren't present in the alpha-wrap input. No-op when the
// env var is unset, so a normal run pays nothing.
//
// Vertex indices must be properly shared across faces — for meshes
// emitted with per-fragment duplicate vertices (e.g. inside the
// cellslicer before cross-piece dedup), use a position-keyed counter
// instead.
func reportHolesIfEnabled(stage string, faces [][3]uint32) {
	if !debugHoles {
		return
	}
	wr := voxel.CheckWatertight(faces)
	plog.Printf("  [hole-report] %s: %d faces, %s", stage, len(faces), wr)
}

// assembleSourceMeshData concatenates one or more LoadedModels into a
// single geometry-only MeshData (flat verts/faces, no colors) for the
// white-holes probe. Vertex indices of later models are offset past the
// earlier ones, mirroring how clipPerHalf concatenates the halves, so the
// result lives in the same bed-space frame as OutputMesh.
func assembleSourceMeshData(models []*loader.LoadedModel) *MeshData {
	md := &MeshData{}
	var vbase uint32
	for _, m := range models {
		if m == nil {
			continue
		}
		for _, v := range m.Vertices {
			md.Vertices = append(md.Vertices, v[0], v[1], v[2])
		}
		for _, f := range m.Faces {
			md.Faces = append(md.Faces, vbase+f[0], vbase+f[1], vbase+f[2])
		}
		vbase += uint32(len(m.Vertices))
	}
	return md
}

// flipTriNormal returns the (unnormalized) right-hand normal of triangle abc.
func flipTriNormal(a, b, c [3]float32) [3]float32 {
	e1 := [3]float32{b[0] - a[0], b[1] - a[1], b[2] - a[2]}
	e2 := [3]float32{c[0] - a[0], c[1] - a[1], c[2] - a[2]}
	return [3]float32{
		e1[1]*e2[2] - e1[2]*e2[1],
		e1[2]*e2[0] - e1[0]*e2[2],
		e1[0]*e2[1] - e1[1]*e2[0],
	}
}

func flipDot3(a, b [3]float32) float32 { return a[0]*b[0] + a[1]*b[1] + a[2]*b[2] }

// reportFlipsIfEnabled, gated on DITHERFORGE_FLIP_REPORT, classifies every
// clip-output face as aligned or inverted relative to the nearest
// source-surface triangle (compared in the same frame: per split half, the
// half's bed-space source; otherwise lo.Model). It reports the inverted
// fraction and buckets the inverted faces by orientation (horizontal /
// slanted / vertical) to test whether the white holes concentrate on
// surfaces lying parallel to the slab planes (the degenerate-clip theory).
// Source lookup is a flat XY SpatialIndex query picking the candidate
// triangle whose PLANE is nearest the output-face centroid (perpendicular
// distance). Perpendicular distance reliably picks the originating source
// face (≈0) over the opposite face of a thin wall (≈wall thickness), so
// thin walls don't produce spurious antiparallel matches.
func reportFlipsIfEnabled(clipped cellslicer.ClipResult, shellHalfIdx []byte, lo *loadOutput, so *splitOutput) {
	if !debugFlips {
		return
	}
	// One source index per frame the output may live in.
	type srcIdx struct {
		model *loader.LoadedModel
		idx   *voxel.SpatialIndex
	}
	srcFor := map[byte]srcIdx{}
	mkIdx := func(m *loader.LoadedModel) srcIdx {
		return srcIdx{model: m, idx: voxel.NewSpatialIndex(m, 2.0)}
	}
	if so != nil && so.Enabled {
		for h := byte(0); int(h) < len(so.Halves); h++ {
			srcFor[h] = mkIdx(so.Halves[h])
		}
	} else {
		srcFor[0] = mkIdx(lo.Model)
	}

	V := clipped.Verts
	// Buckets: [0]=horizontal(|nz|>0.7) [1]=slanted [2]=vertical(|nz|<0.3).
	var invByOri, totByOri [3]int
	// Per split half: inverted / classified.
	var invByHalf, totByHalf [2]int
	var nInverted, nClassified, nNoSrc, nLowConf int
	bmin := [3]float32{1e30, 1e30, 1e30}
	bmax := [3]float32{-1e30, -1e30, -1e30}
	oriBucket := func(nz float32) int {
		az := nz
		if az < 0 {
			az = -az
		}
		switch {
		case az > 0.7:
			return 0
		case az < 0.3:
			return 2
		default:
			return 1
		}
	}
	for fi, f := range clipped.Faces {
		a, b, c := V[f[0]], V[f[1]], V[f[2]]
		n := flipTriNormal(a, b, c)
		nl := float32(math.Sqrt(float64(flipDot3(n, n))))
		if nl < 1e-12 {
			continue
		}
		nu := [3]float32{n[0] / nl, n[1] / nl, n[2] / nl}
		cx := (a[0] + b[0] + c[0]) / 3
		cy := (a[1] + b[1] + c[1]) / 3
		cz := (a[2] + b[2] + c[2]) / 3
		ctr := [3]float32{cx, cy, cz}
		h := byte(0)
		if shellHalfIdx != nil && fi < len(shellHalfIdx) {
			h = shellHalfIdx[fi]
		}
		s, ok := srcFor[h]
		if !ok {
			continue
		}
		cand := s.idx.Candidates(cx, cy)
		bestD := float32(1e30)
		var bestNU [3]float32
		found := false
		for _, ti := range cand {
			sf := s.model.Faces[ti]
			sa, sb, sc := s.model.Vertices[sf[0]], s.model.Vertices[sf[1]], s.model.Vertices[sf[2]]
			sn := flipTriNormal(sa, sb, sc)
			snl := float32(math.Sqrt(float64(flipDot3(sn, sn))))
			if snl < 1e-12 {
				continue
			}
			snu := [3]float32{sn[0] / snl, sn[1] / snl, sn[2] / snl}
			// Perpendicular distance from output centroid to this
			// source triangle's plane.
			rel := [3]float32{ctr[0] - sa[0], ctr[1] - sa[1], ctr[2] - sa[2]}
			d := flipDot3(rel, snu)
			if d < 0 {
				d = -d
			}
			if d < bestD {
				bestD = d
				bestNU = snu
				found = true
			}
		}
		if !found {
			nNoSrc++
			continue
		}
		al := flipDot3(nu, bestNU)
		// Confidence gate: the originating source face is co-planar with
		// the output face, so |alignment| must be near 1. A low |al| means
		// the nearest plane is a different surface (a corner/edge match) —
		// don't score it either way.
		aal := al
		if aal < 0 {
			aal = -aal
		}
		if aal < 0.5 {
			nLowConf++
			continue
		}
		ori := oriBucket(nu[2])
		nClassified++
		totByOri[ori]++
		if h < 2 {
			totByHalf[h]++
		}
		if al < 0 {
			nInverted++
			invByOri[ori]++
			if h < 2 {
				invByHalf[h]++
			}
			for k := 0; k < 3; k++ {
				if ctr[k] < bmin[k] {
					bmin[k] = ctr[k]
				}
				if ctr[k] > bmax[k] {
					bmax[k] = ctr[k]
				}
			}
		}
	}
	pct := func(a, b int) float64 {
		if b == 0 {
			return 0
		}
		return 100 * float64(a) / float64(b)
	}
	plog.Printf("  [flip-report] %d/%d confident faces inverted (%.3f%%); %d no-source, %d low-confidence (skipped)",
		nInverted, nClassified, pct(nInverted, nClassified), nNoSrc, nLowConf)
	plog.Printf("  [flip-report] by orientation  horizontal: %d/%d (%.2f%%)  slanted: %d/%d (%.2f%%)  vertical: %d/%d (%.2f%%)",
		invByOri[0], totByOri[0], pct(invByOri[0], totByOri[0]),
		invByOri[1], totByOri[1], pct(invByOri[1], totByOri[1]),
		invByOri[2], totByOri[2], pct(invByOri[2], totByOri[2]))
	if so != nil && so.Enabled {
		plog.Printf("  [flip-report] by half  half0: %d/%d (%.2f%%)  half1: %d/%d (%.2f%%)",
			invByHalf[0], totByHalf[0], pct(invByHalf[0], totByHalf[0]),
			invByHalf[1], totByHalf[1], pct(invByHalf[1], totByHalf[1]))
	}
	if nInverted > 0 {
		plog.Printf("  [flip-report] inverted bbox X=[%.1f..%.1f] Y=[%.1f..%.1f] Z=[%.1f..%.1f]",
			bmin[0], bmax[0], bmin[1], bmax[1], bmin[2], bmax[2])
	}
}

// pipelineRun is a demand-driven driver for one pipeline invocation.
// The stage graph itself — names, dependencies, cache policy, bodies —
// is declared as data in the stageDefs table (stagedef.go); resolve
// walks it. Each typed accessor below (Parse, Load, …, Merge) is a
// thin facade over resolve(StageX), which:
//
//  1. Returns memoized output if this Run has already computed it.
//  2. Otherwise asks the cache. If the cache hits (disk),
//     runStageCached emits a UI marker and the body never runs.
//  3. On a cache miss, resolves the stage's declared Deps, then runs
//     its body.
//
// A "make"-like dependency graph: top-level callers ask for the
// outputs they need (typically Load/Sticker for previews, Merge/
// Palette for export). Intermediate stages (Voxelize, Palette,
// Dither, Clip, …) are loaded only when something downstream of them
// can't be served from cache.
type pipelineRun struct {
	ctx       context.Context
	cache     *StageCache
	opts      Options
	tracker   progress.Tracker
	onWarning func(kind, message string)
	// onOutputPreview, when set, receives flat-grey snapshots of the
	// output geometry from the load/split stages (already scaled to
	// preview-mm) so the Output Model viewer fills in before colours
	// are ready. See Callbacks.OnOutputPreviewMesh.
	onOutputPreview func(*MeshData, float32)

	// memo holds per-Run resolved stage outputs: once a stage has been
	// resolved, subsequent consumers within the same Run skip the
	// cache lookup. Lazily allocated by resolve.
	memo map[StageID]any

	// debugSourceMesh is the clip-stage input geometry captured for the
	// white-holes probe (DITHERFORGE_FLIP_REPORT). nil in normal runs.
	debugSourceMesh *MeshData
}

// Typed stage accessors — the public face of the stageDefs table.

func (r *pipelineRun) Parse() (*loader.LoadedModel, error) {
	return resolveTyped[loader.LoadedModel](r, StageParse)
}

func (r *pipelineRun) Preload() (*preloadOutput, error) {
	return resolveTyped[preloadOutput](r, StagePreload)
}

func (r *pipelineRun) Load() (*loadOutput, error) {
	return resolveTyped[loadOutput](r, StageLoad)
}

func (r *pipelineRun) Split() (*splitOutput, error) {
	return resolveTyped[splitOutput](r, StageSplit)
}

func (r *pipelineRun) Sticker() (*stickerOutput, error) {
	return resolveTyped[stickerOutput](r, StageSticker)
}

func (r *pipelineRun) Voxelize() (*voxelizeOutput, error) {
	return resolveTyped[voxelizeOutput](r, StageVoxelize)
}

func (r *pipelineRun) Palette() (*paletteOutput, error) {
	return resolveTyped[paletteOutput](r, StagePalette)
}

func (r *pipelineRun) Dither() (*ditherOutput, error) {
	return resolveTyped[ditherOutput](r, StageDither)
}

func (r *pipelineRun) Clip() (*clipOutput, error) {
	return resolveTyped[clipOutput](r, StageClip)
}

func (r *pipelineRun) Merge() (*mergeOutput, error) {
	return resolveTyped[mergeOutput](r, StageMerge)
}

func (r *pipelineRun) checkCancel() error {
	if r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	return nil
}

// resolveFractionalOptions converts the size-relative option fields —
// Split.Offset, Stickers[].Center, Stickers[].Scale, and
// BaseColorMaterialXTileMM — from a fraction of the scaled model's max
// extent into the absolute pipeline-mm the stages consume. It runs once,
// at the top of RunCached, before any stage that reads those fields
// resolves (so every stage hashes the resolved mm values consistently).
//
// The denominator is preloadOutput.ScaledMaxExtentMM, captured before
// decimation/alpha-wrap so it is stable. Legacy (pre-0.9.6) settings
// files already store absolute mm and set LegacyAbsoluteUnits, which
// short-circuits the conversion. Direct-stage unit tests bypass RunCached
// entirely, so they continue to supply raw mm.
//
// The derived (non-fractional) fields resolve on BOTH paths: the legacy
// short-circuit still runs resolveShellThickness, mirroring the ordering in
// applyFractionalOptions. Otherwise a legacy run would hash
// ShellThicknessMM = 0 into the palette key while every post-run cache reader
// (which goes through applyFractionalOptions) resolves it to a real thickness
// and computes a different key — "pipeline has not been run yet" on export.
func (r *pipelineRun) resolveFractionalOptions() error {
	if r.opts.LegacyAbsoluteUnits {
		r.opts = resolveShellThickness(r.opts)
		return nil
	}
	pre, err := r.Preload()
	if err != nil {
		return err
	}
	r.opts = applyFractionalOptions(r.opts, float64(pre.ScaledMaxExtentMM))
	return nil
}

// layeredShellFallbackMM is the shell thickness the layered TD model falls
// back to when the printer profile can't supply one (matches the historical
// default and voxel.EffectivePalette's own s ≤ 0 fallback).
const layeredShellFallbackMM = 0.84

// applyFractionalOptions resolves the derived-only option fields into absolute
// pipeline-mm. It (1) derives ShellThicknessMM from the printer process profile
// when the layered TD model is active (see resolveShellThickness) and (2)
// converts the size-relative fields (stored as a fraction of the scaled model's
// max extent) into mm given that extent. The Stickers slice is cloned before
// mutation so the caller's backing array is never corrupted.
//
// Shell thickness is resolved unconditionally (it doesn't depend on the model
// extent); only the fractional conversion is skipped for legacy (absolute-unit)
// settings or a non-positive extent.
//
// MUST stay in lockstep with what RunCached resolves: stage cache keys are
// computed from the RESOLVED opts, so ExportFile (and any other post-run cache
// reader) has to apply the identical conversion or its keys won't match the
// blobs RunCached wrote. See the "pipeline has not been run yet" regression.
func applyFractionalOptions(opts Options, ext float64) Options {
	opts = resolveShellThickness(opts)
	if opts.LegacyAbsoluteUnits || ext <= 0 {
		return opts
	}
	opts.Split.Offset *= ext
	opts.BaseColorMaterialXTileMM *= ext
	if len(opts.Stickers) > 0 {
		sts := make([]Sticker, len(opts.Stickers))
		copy(sts, opts.Stickers)
		for i := range sts {
			sts[i].Center[0] *= ext
			sts[i].Center[1] *= ext
			sts[i].Center[2] *= ext
			sts[i].Scale *= ext
		}
		opts.Stickers = sts
	}
	return opts
}

// resolveShellThickness derives opts.ShellThicknessMM from the selected
// printer's process profile — the same profile ditherforge embeds into the
// exported 3MF, so it is the ground truth for the print's actual wall
// thickness. It is a no-op unless HonorTD is set; when inactive, ShellThicknessMM
// is left zero (neither hashed nor read then). HonorTD alone (not just the
// layered TD model) triggers resolution, because TD-aware palette selection
// needs a real shell thickness under the area model too. On any resolution
// failure it falls back to layeredShellFallbackMM and logs one warning.
func resolveShellThickness(opts Options) Options {
	if !opts.HonorTD {
		return opts
	}
	printerID, n, proc, ok := resolveProcessProfile(opts)
	if ok {
		if shell, sok := export3mf.ShellThicknessMM(printerID, n, proc); sok {
			opts.ShellThicknessMM = shell
			return opts
		}
	}
	opts.ShellThicknessMM = layeredShellFallbackMM
	plog.Printf("TD: could not derive shell thickness from %s nozzle %.2f layer %.3f mm profile; "+
		"using %.2f mm fallback", printerID, opts.NozzleDiameter, opts.LayerHeight, layeredShellFallbackMM)
	return opts
}

// ----- Stage methods -----

// decimateErrorBudget translates a voxel cell size into the QEM cost
// ceiling we hand to DecimateMesh: the squared half-cell. QEM cost
// tracks the squared distance the merged vertex moves from every
// tangent plane it represents (sums quadrics across collapses), so
// capping it at (cellSize/2)² keeps any single vertex from drifting
// more than ~½ a voxel from the original surface. Below voxelization's
// resolving power -- safe to compress everywhere in the pipeline that
// uses voxel cell sizing.
func decimateErrorBudget(cellSize float32) float64 {
	half := float64(cellSize) / 2
	return half * half
}

// runParse is StageParse's body (see stageDefs).
func (r *pipelineRun) runParse() (any, error) {
	stage := progress.BeginStage(r.tracker, stageNames[StageParse], false, 0)
	defer stage.Done()
	plog.Printf("Parsing %s...", r.opts.Input)
	t := time.Now()
	loaded, err := loadModel(r.opts.Input, r.opts.ObjectIndex)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", filepath.Ext(r.opts.Input), err)
	}
	plog.Printf("  Parsed: %d vertices, %d faces in %.1fs",
		len(loaded.Vertices), len(loaded.Faces), time.Since(t).Seconds())
	return loaded, nil
}

// afterLoad is StageLoad's After hook: it reapplies the base-color
// override on top of the (possibly cached) load output on EVERY
// resolve. Idempotent, and cheap when nothing changed. A load output
// decoded from disk needs the parse output to restore pristine colors;
// one built by this run and never overridden does not.
//
// r.Parse is threaded in so applyBaseColor can recompute the pristine
// parse output if the disk sweep evicted its blob (a re-entrant resolve
// of the upstream Parse stage, memoized so it's cheap on repeat calls —
// runPreload's body already calls r.Parse the same way).
//
// Returns the (possibly copy-on-write replaced) loadOutput for the driver
// to re-memoize; see applyBaseColor for why the bake can't happen in
// place on the object cache.set is encoding.
func afterLoad(r *pipelineRun, out any) (any, error) {
	lo, err := applyBaseColor(r.ctx, r.cache, out.(*loadOutput), r.opts, r.tracker, r.Parse)
	if err != nil {
		return nil, err
	}
	return lo, nil
}

// runPreload is StagePreload's body (see stageDefs): the cheap half of
// loading. It clones, unit-scales, and Z-normalizes the parsed model and
// builds the input preview mesh — everything the GUI needs to show the
// input model immediately, before StageLoad's slow decimate/alpha-wrap
// pass ("Preparing geometry").
func (r *pipelineRun) runPreload() (any, error) {
	raw, err := r.Parse()
	if err != nil {
		return nil, err
	}
	stage := progress.BeginStage(r.tracker, stageNames[StagePreload], false, 0)
	defer stage.Done()

	inputExt := strings.ToLower(filepath.Ext(r.opts.Input))
	unitScale := unitScaleForExt(inputExt)
	scale := unitScale * r.opts.Scale

	model := loader.CloneForEdit(raw)
	totalScale := scale
	if r.opts.Size != nil {
		ext := modelMaxExtent(model) * scale
		if ext != *r.opts.Size {
			totalScale = scale * (*r.opts.Size / ext)
		}
	}
	if totalScale != 1 {
		loader.ScaleModel(model, totalScale)
	}
	normalizeZ(model)

	ex := modelExtents(model)
	plog.Printf("  Extent: %.1f x %.1f x %.1f mm", ex[0], ex[1], ex[2])

	scaledMaxExtent := modelMaxExtent(model)
	return &preloadOutput{
		Model:             model,
		InputMesh:         buildInputMeshData(model),
		PreviewScale:      unitScale / totalScale,
		ExtentMM:          scaledMaxExtent * unitScale / totalScale,
		ScaledMaxExtentMM: scaledMaxExtent,
	}, nil
}

// previewOutputGeometry pushes a flat-grey snapshot of in-progress
// output geometry to the Output Model viewer. mesh is in pipeline-mm
// and gets scaled to preview-mm here (matching the output-mesh path).
// Cheap no-op when no preview callback is registered (CLI / tests).
func (r *pipelineRun) previewOutputGeometry(mesh *MeshData, pvScale float32) {
	if r.onOutputPreview == nil || mesh == nil {
		return
	}
	r.onOutputPreview(ScalePreviewMesh(mesh, pvScale), pvScale)
}

// runLoad is StageLoad's body (see stageDefs): the heavy half of
// loading — decimation and optional alpha-wrap — applied on top of the
// already-scaled, Z-normalized mesh from StagePreload.
func (r *pipelineRun) runLoad() (any, error) {
	pl, err := r.Preload()
	if err != nil {
		return nil, err
	}
	label := stageNames[StageLoad]
	switch r.opts.MeshRepair {
	case RepairAlphaWrap:
		label += " (including alpha-wrap)"
	case RepairFWN:
		label += " (including mesh repair)"
	}
	stage := progress.BeginStage(r.tracker, label, false, 0)
	defer stage.Done()

	// Own editable copy: this stage edits the geometry, and StagePreload's
	// cached model must stay pristine (it feeds the immediate bare input
	// preview).
	model := loader.CloneForEdit(pl.Model)

	if err := r.checkCancel(); err != nil {
		return nil, err
	}

	// Load-time decimation: prune geometry to voxel resolution on every
	// load, alpha-wrap or not. errorBudget bounds geometric drift to ~½ a
	// voxel cell -- finer detail than that won't survive voxelization
	// downstream, so it's safe to discard here. Only the geometry `model`
	// is decimated; the pristine mesh stays intact for ColorModel below
	// (UVs, textures, and per-face colors feed color sampling at full
	// resolution). When alpha-wrap is enabled this decimated mesh is also
	// the wrap input, so the wrapper rebuilds from an already-pruned
	// surface.
	geomModel := model
	if !r.opts.NoSimplify {
		cellSize := voxelCellSizes(r.opts).UpperXY
		budget := decimateErrorBudget(cellSize)
		dec, derr := voxel.DecimateMesh(r.ctx, model, 1, cellSize, budget, false, progress.NullTracker{})
		if derr != nil {
			return nil, fmt.Errorf("load decimate: %w", derr)
		}
		if len(dec.Faces) < len(model.Faces) {
			plog.Printf("  Decimate: %d faces -> %d faces (cellSize=%.3f mm)",
				len(model.Faces), len(dec.Faces), cellSize)
			geomModel = dec
		}
		if err := r.checkCancel(); err != nil {
			return nil, err
		}
	}

	// First grey preview of the output geometry, right after decimation —
	// the user sees the model's silhouette before alpha-wrap/voxelize run.
	if r.onOutputPreview != nil {
		r.previewOutputGeometry(buildWrappedMeshData(geomModel), pl.PreviewScale)
	}

	if r.opts.RepairEnabled() {
		switch r.opts.MeshRepair {
		case RepairAlphaWrap:
			alpha := r.opts.AlphaWrapAlpha
			if alpha <= 0 {
				alpha = r.opts.NozzleDiameter
			}
			offset := r.opts.AlphaWrapOffset
			if offset <= 0 {
				offset = alpha / 30
			}

			plog.Printf("  Alpha-wrap: alpha=%.3f mm, offset=%.3f mm starting", alpha, offset)
			tWrap := time.Now()
			wrapped, werr := alphawrap.Wrap(geomModel, alpha, offset)
			if werr != nil {
				return nil, fmt.Errorf("alpha-wrap: %w", werr)
			}
			plog.Printf("  Alpha-wrap: %d vertices, %d faces in %.1fs",
				len(wrapped.Vertices), len(wrapped.Faces), time.Since(tWrap).Seconds())
			geomModel = wrapped
			reportHolesIfEnabled("alpha-wrap output", wrapped.Faces)

		case RepairFWN:
			// Anisotropic auto pitch: XY resolves to the nozzle diameter,
			// Z to the layer height, so the remesh grid matches the
			// printer's feature size on each axis. FWNDetailXY/FWNDetailZ
			// override each axis independently (mm; 0 = auto). LayerHeight
			// falls back to the nozzle diameter when it is not positive.
			pitchXY := r.opts.FWNDetailXY
			if pitchXY <= 0 {
				pitchXY = r.opts.NozzleDiameter
			}
			pitchZ := r.opts.FWNDetailZ
			if pitchZ <= 0 {
				pitchZ = r.opts.LayerHeight
				if pitchZ <= 0 {
					pitchZ = r.opts.NozzleDiameter
				}
			}

			plog.Printf("  Mesh repair (fwn): pitchXY=%.3f mm pitchZ=%.3f mm starting", pitchXY, pitchZ)
			tRepair := time.Now()
			repaired, effXY, effZ, rerr := fwnrepair.Repair(r.ctx, geomModel, pitchXY, pitchZ)
			if rerr != nil {
				return nil, fmt.Errorf("fwn-repair: %w", rerr)
			}
			plog.Printf("  Mesh repair (fwn): %d vertices, %d faces at pitchXY=%.3f mm pitchZ=%.3f mm in %.1fs",
				len(repaired.Vertices), len(repaired.Faces), effXY, effZ, time.Since(tRepair).Seconds())
			if effXY > pitchXY {
				plog.Printf("  Mesh repair (fwn): requested pitchXY %.3f mm raised to %.3f mm (384-cell axis cap)",
					pitchXY, effXY)
			}
			if effZ > pitchZ {
				plog.Printf("  Mesh repair (fwn): requested pitchZ %.3f mm raised to %.3f mm (384-cell axis cap)",
					pitchZ, effZ)
			}
			geomModel = repaired
			reportHolesIfEnabled("fwn-repair output", repaired.Faces)
		}

		if err := r.checkCancel(); err != nil {
			return nil, err
		}

		// Post-repair decimation: the repaired skin is dense (alpha-wrap
		// emits ~one face per α² of surface area; the FWN remesh emits
		// marching-cubes triangles at grid resolution), but downstream
		// stages (Sticker, Voxelize) only need detail at voxel cell
		// resolution. errorBudget caps drift at ½ a cell, so flat regions
		// collapse aggressively while curved silhouettes stop being
		// thinned once cumulative drift would exceed what voxelization
		// can resolve.
		if !r.opts.NoSimplify {
			cellSize := voxelCellSizes(r.opts).UpperXY
			budget := decimateErrorBudget(cellSize)
			postDec, derr := voxel.DecimateMesh(r.ctx, geomModel, 1, cellSize, budget, false, progress.NullTracker{})
			if derr != nil {
				return nil, fmt.Errorf("post-repair decimate: %w", derr)
			}
			if len(postDec.Faces) < len(geomModel.Faces) {
				plog.Printf("  Post-repair decimate: %d faces -> %d faces (cellSize=%.3f mm)",
					len(geomModel.Faces), len(postDec.Faces), cellSize)
				geomModel = postDec
			}
			reportHolesIfEnabled("post-repair decimate output", geomModel.Faces)
			if err := r.checkCancel(); err != nil {
				return nil, err
			}
		}

		// Updated grey preview once the repaired skin is built, replacing
		// the post-decimation silhouette with the watertight repair shape.
		if r.onOutputPreview != nil {
			r.previewOutputGeometry(buildWrappedMeshData(geomModel), pl.PreviewScale)
		}
	}

	return &loadOutput{
		Model:        geomModel,
		ColorModel:   model,
		PreviewScale: pl.PreviewScale,
		ExtentMM:     pl.ExtentMM,
		// Freshly built: FaceBaseColor is pristine and the (empty)
		// appliedBaseColor* markers describe it accurately. A
		// disk-decoded loadOutput leaves this false; see the field doc.
		markersValid: true,
	}, nil
}

// runSplit is StageSplit's body (see stageDefs).
func (r *pipelineRun) runSplit() (any, error) {
	lo, err := r.Load()
	if err != nil {
		return nil, err
	}
	stage := progress.BeginStage(r.tracker, stageNames[StageSplit], false, 0)
	defer stage.Done()

	// Disabled-passthrough: emit the stage event so the UI shows
	// "Splitting" ticking by, then return a marker output that
	// downstream stages treat as "no split."
	if !r.opts.Split.Enabled {
		return &splitOutput{Enabled: false}, nil
	}

	// Split requires a watertight input; the design doc says the
	// frontend forces a mesh-repair mode on when Split is enabled.
	// Surface the precondition violation here so the user sees a
	// clear error rather than a downstream "non-manifold cut
	// polygon" message from split.Cut.
	if !r.opts.RepairEnabled() {
		return nil, fmt.Errorf("split: requires mesh repair (fwn or alphawrap); split.Cut needs a watertight input mesh, see docs/SPLIT.md")
	}

	tSplit := time.Now()

	// Translate Options.Split into split.Cut + split.Layout calls.
	// The cut plane is the chosen principal axis tilted by the two
	// angles, passing through the silhouette pivot. splitPlanePivot is
	// shared with the preview so the rendered quad matches the real
	// cut, and TiltADeg=TiltBDeg=0 reproduces split.AxisPlane exactly.
	//
	// Clamp the axis to {0,1,2} once here. The geometry helpers
	// (TiltedFrame, splitPlanePivot, FrameAlignRotation) all clamp an
	// out-of-range axis to Z internally, so res.Axis must be the same
	// clamped value — otherwise Layout's orientationAxis()==res.Axis gate
	// (orientationAxis only ever returns 0/1/2) would never match and
	// CapAlign would be silently skipped, leaving a tilted cap unseated.
	splitAxis := r.opts.Split.Axis
	if splitAxis < 0 || splitAxis > 2 {
		splitAxis = 2
	}
	normal, _, _ := split.TiltedFrame(splitAxis, r.opts.Split.TiltADeg, r.opts.Split.TiltBDeg)
	pivot := splitPlanePivot(lo.Model.Vertices, splitAxis, r.opts.Split.Offset)
	plane := split.PlaneThrough(normal, pivot)
	conn := split.ConnectorSettings{
		Style:       parseConnectorStyle(r.opts.Split.ConnectorStyle),
		Count:       r.opts.Split.ConnectorCount,
		DiamMM:      r.opts.Split.ConnectorDiamMM,
		DepthMM:     r.opts.Split.ConnectorDepthMM,
		ClearanceMM: r.opts.Split.ClearanceMM,
	}
	// Cut runs on lo.Model. The frontend forces a mesh-repair mode
	// on when Split is enabled (see docs/SPLIT.md "Watertight
	// requirement"), so lo.Model is watertight under correct
	// frontend wiring. If a caller bypasses that guard,
	// split.Cut surfaces a clear error.
	res, err := split.Cut(lo.Model, plane, conn)
	if err != nil {
		return nil, fmt.Errorf("split.Cut: %w", err)
	}
	res.Orientation = [2]split.Orientation{
		parseOrientation(r.opts.Split.Orientation[0]),
		parseOrientation(r.opts.Split.Orientation[1]),
	}
	// Tell Layout which axis the plane was tilted off and how to undo
	// the tilt, so a "cut face up/down" orientation seats the tilted cap
	// flat on the bed. No-op when the cut is axis-aligned.
	res.Axis = splitAxis
	res.CapAlign = split.FrameAlignRotation(splitAxis, r.opts.Split.TiltADeg, r.opts.Split.TiltBDeg)
	// Bed gap between the two laid-out halves. Hardcoded — users
	// who need a different layout rearrange in the slicer.
	const bedGapMM = 5.0
	xforms := split.Layout(res, bedGapMM)

	// Grey preview of both halves laid out on the bed — replaces the
	// pre-split wrap silhouette so the user sees the cut + layout before
	// voxelize/dither produce the coloured result.
	if r.onOutputPreview != nil {
		r.previewOutputGeometry(buildSplitPreviewMesh(res.Halves), lo.PreviewScale)
	}

	plog.Printf("  Split: cut and laid out two halves in %.1fs (half 0: %d verts, %d faces; half 1: %d verts, %d faces)",
		time.Since(tSplit).Seconds(),
		len(res.Halves[0].Vertices), len(res.Halves[0].Faces),
		len(res.Halves[1].Vertices), len(res.Halves[1].Faces))
	return &splitOutput{
		Enabled:    true,
		Halves:     res.Halves,
		Xform:      xforms,
		CutNormal:  plane.Normal,
		CutPlaneD:  plane.D,
		Connectors: res.Connectors,
	}, nil
}

// parseConnectorStyle converts the Options string into the typed
// split.ConnectorStyle. Unknown values fall back to NoConnectors;
// we trust the frontend to send valid strings.
func parseConnectorStyle(s string) split.ConnectorStyle {
	switch s {
	case "pegs":
		return split.Pegs
	case "pegs-high":
		return split.PegsHigh
	case "dowels":
		return split.Dowels
	default:
		return split.NoConnectors
	}
}

// parseOrientation converts the Options string into the typed
// split.Orientation. Empty / unknown values — including legacy
// "original" and "seam-*" settings — fall back to OrientZUp (the
// model's authored +Z up).
func parseOrientation(s string) split.Orientation {
	switch s {
	case "z-down":
		return split.OrientZDown
	case "x-up":
		return split.OrientXUp
	case "x-down":
		return split.OrientXDown
	case "y-up":
		return split.OrientYUp
	case "y-down":
		return split.OrientYDown
	default:
		return split.OrientZUp
	}
}

// runSticker is StageSticker's body (see stageDefs).
func (r *pipelineRun) runSticker() (any, error) {
	lo, err := r.Load()
	if err != nil {
		return nil, err
	}
	return r.computeSticker(lo)
}

func (r *pipelineRun) computeSticker(lo *loadOutput) (*stickerOutput, error) {
	if len(r.opts.Stickers) == 0 {
		progress.BeginStage(r.tracker, stageNames[StageSticker], false, 0).Done()
		return &stickerOutput{}, nil
	}
	var sourceModel *loader.LoadedModel
	if r.opts.RepairEnabled() {
		sourceModel = lo.Model
	} else {
		sourceModel = lo.ColorModel
	}
	model := loader.DeepCloneForMutation(sourceModel)
	adj := voxel.BuildTriAdjacency(model)
	si := voxel.NewSpatialIndex(model, 2)

	const stickerUnits = 1000
	stage := progress.BeginStage(r.tracker, stageNames[StageSticker], true, len(r.opts.Stickers)*stickerUnits)
	defer stage.Done()

	var decals []*voxel.StickerDecal
	for i, s := range r.opts.Stickers {
		if s.Mode == "" {
			s.Mode = "projection"
		}
		base := i * stickerUnits
		onProgress := func(frac float64) {
			if frac < 0 {
				frac = 0
			}
			if frac > 1 {
				frac = 1
			}
			stage.Progress(base + int(frac*float64(stickerUnits)))
		}

		f, err := os.Open(s.ImagePath)
		if err != nil {
			return nil, fmt.Errorf("sticker %s: %w", s.ImagePath, err)
		}
		img, _, err := image.Decode(f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("sticker %s: %w", s.ImagePath, err)
		}

		bounds := img.Bounds()
		if bounds.Dx() == 0 || bounds.Dy() == 0 {
			plog.Printf("  Sticker %s: 0x0 image, skipping", s.ImagePath)
			stage.Progress(base + stickerUnits)
			continue
		}

		var decal *voxel.StickerDecal
		switch s.Mode {
		case "unfold":
			seedTri := voxel.FindSeedTriangle(s.Center, model, si)
			if seedTri < 0 {
				plog.Printf("  Sticker %s: no triangle found near center, skipping", s.ImagePath)
				stage.Progress(base + stickerUnits)
				continue
			}
			decal, err = voxel.BuildStickerDecal(r.ctx, model, adj, img,
				seedTri, s.Center, s.Normal, s.Up, s.Scale, s.Rotation, s.MaxAngle,
				onProgress)
			if err != nil {
				return nil, err
			}
		case "projection":
			decal, err = voxel.BuildStickerDecalProjection(r.ctx, model, img,
				s.Center, s.Normal, s.Up, s.Scale, s.Rotation, onProgress)
			if err != nil {
				return nil, err
			}
			if len(decal.TriUVs) == 0 {
				plog.Printf("  Sticker %s: no front-facing geometry within projection rect, skipping", s.ImagePath)
				stage.Progress(base + stickerUnits)
				continue
			}
		default:
			return nil, fmt.Errorf("sticker %s: unknown mode %q", s.ImagePath, s.Mode)
		}
		plog.Printf("  Sticker %s: %d triangles covered", s.ImagePath, len(decal.TriUVs))
		if decal.LSCMResidual > 1e-5 && r.onWarning != nil {
			r.onWarning(progress.WarnKindGeneric, fmt.Sprintf(
				"Sticker %q didn't unfold cleanly (residual %.1e). The mesh in this region has very-poor-quality triangles; the sticker may look distorted. Try alpha-wrap or a different placement.",
				filepath.Base(s.ImagePath), decal.LSCMResidual))
		}
		decals = append(decals, decal)
		stage.Progress(base + stickerUnits)
	}

	so := &stickerOutput{
		Decals:        decals,
		Model:         model,
		FromAlphaWrap: r.opts.RepairEnabled(),
	}
	so.si = si
	return so, nil
}

// Voxelize partitions the geometry mesh into cellslicer slabs and
// cells, samples a color per cell from the texture-bearing color
// mesh (applying the color-pin/adjustment correction at sample time,
// see buildColorCorrect), and builds the cell-adjacency graph used by
// Dither. Output cells (visible only) feed Palette → Dither; the full
// per-slab cell polygons (vo.CellSlabs) feed Clip.
// runVoxelize is StageVoxelize's body (see stageDefs).
func (r *pipelineRun) runVoxelize() (any, error) {
	lo, err := r.Load()
	if err != nil {
		return nil, err
	}
	// Resolve the sticker stage and feed its decals into cell
	// sampling below. Base color always comes from ColorModel; each
	// decal is composited via a second nearest-tri lookup against the
	// sticker substrate (stickerOut.Model) — a clone of ColorModel
	// (projection/unfold) or the alpha-wrap mesh. Both configurations
	// use the same two-lookup path, so there is no alpha-wrap special
	// case here. stickerOut.Model lives in the same original-mesh
	// frame ColorModel does, so the per-half colorXform maps sample
	// points correctly for both lookups.
	stickerOut, err := r.Sticker()
	if err != nil {
		return nil, err
	}
	// Split, when enabled, drives the per-half cellslicer pass
	// below: each half's bed-space geometry is sliced and sampled
	// independently. See docs/split-cellslicer.md.
	so, err := r.Split()
	if err != nil {
		return nil, err
	}

	voxelSizes := voxelCellSizes(r.opts)
	cellSizeUpper := voxelSizes.UpperXY
	if cellSizeUpper <= 0 {
		cellSizeUpper = 0.4
	}
	cellSizeLayer0 := voxelSizes.Layer0XY
	if cellSizeLayer0 <= 0 {
		cellSizeLayer0 = cellSizeUpper
	}
	// Single policy point: layer 0 = the bottom slab. Used by
	// PartitionSlabAnalytic, SampleSlab, and AddWithinSlabAdjacency.
	cellSizeForSlab := func(i int) float32 {
		if i == 0 {
			return cellSizeLayer0
		}
		return cellSizeUpper
	}
	layerH := r.opts.LayerHeight
	if layerH <= 0 {
		layerH = 0.2
	}
	// The printer's first layer is typically taller than the rest
	// (e.g. Snapmaker U1 prints 0.2mm initial under 0.08mm layers).
	// Size the bottom slab to match so each mesh slab aligns 1:1 with
	// a print layer and the slicer cuts through slab interiors, not
	// the horizontal seams between them. See SlabBoundaryPlanesFirst.
	firstLayerH := voxelSizes.Layer0Z
	if firstLayerH <= 0 {
		firstLayerH = layerH
	}

	// The slab count (the natural work unit) is only known after
	// slicing, so the bar is normalized to ScaleTotal and each
	// unit/phase maps onto a weighted window of it — see Stage.Span.
	stage := progress.BeginStage(r.tracker, stageNames[StageVoxelize], true, progress.ScaleTotal)
	defer stage.Done()

	// Color sampling reads from ColorModel (original-mesh coords,
	// uncut and unmoved by Split). The spatial index is built once
	// and shared across both halves. When Split is enabled, each
	// half's geometry is sliced in its own bed-space frame and a
	// per-half inverse layout transform maps sample points back to
	// ColorModel coords. See docs/split-cellslicer.md.
	colorModel := lo.ColorModel
	spatial := voxel.NewSpatialIndex(colorModel, cellSizeUpper)

	// Per-face exterior visibility for color sampling: cells must take
	// their color from surfaces visible from outside the model, not
	// from interior geometry hugging the skin (flood-fill pocket caps
	// sit 0.02–0.2mm under the painted surface and otherwise win the
	// nearest-tri race about half the time, bleeding their base color
	// into surface cells). The classification gets the leading window
	// of the stage bar; the per-unit cellslicer windows below start
	// after it. 4% matches its measured wall-clock share (~3s for a
	// 574k-face model vs a minutes-long stage) — like the pct()
	// weights in sliceSampleHalf, it only shapes the bar.
	visSpanHi := progress.ScaleTotal * 4 / 100
	colorBVH, faceVis, visErr := computeFaceVisibility(r.ctx, colorModel, stage.Span(0, visSpanHi))
	if visErr != nil {
		return nil, visErr
	}
	spatial.FaceVisible = faceVis

	// MaterialX base-color override for untextured faces, plumbed
	// into the per-cell sampler. Without it every cell on an
	// untextured face falls back to that face's single centroid-
	// baked FaceBaseColor (the preview approximation), so a
	// triplanar-textured face collapses to one flat color and the
	// dither turns it into noise. Memoized on StageCache, so this
	// shares Load's XML parse + image decode (nil when no MaterialX
	// is configured). Any parse error was already surfaced in Load.
	baseColorOverride, _ := r.cache.baseColorOverride(
		r.opts.BaseColorMaterialX,
		r.opts.BaseColorMaterialXTileMM,
		r.opts.BaseColorMaterialXTriplanarSharpness,
		r.tracker,
	)

	// Sticker substrate + its spatial index for the per-cell decal
	// lookup. All nil when no stickers were placed, in which case
	// SampleSlab falls straight through to the base-color-only path.
	var (
		stickerModel *loader.LoadedModel
		stickerSI    *voxel.SpatialIndex
		decals       []*voxel.StickerDecal
	)
	if len(stickerOut.Decals) > 0 {
		stickerModel = stickerOut.Model
		stickerSI = stickerOut.ensureSI()
		decals = stickerOut.Decals
	}

	// Work units: one per split half (geometry already laid out in
	// bed coords by split.Layout), or a single unit on the whole
	// model when Split is off. colorXform maps a unit's sample
	// points back into ColorModel coords; nil = identity.
	type voxUnit struct {
		geom       *loader.LoadedModel
		colorXform func([3]float32) [3]float32
		halfIdx    byte
	}
	var units []voxUnit
	if so.Enabled {
		for h := 0; h < 2; h++ {
			// Each half's geometry is in bed coords; ApplyInverse maps
			// a sample point back to the original-mesh coords where
			// ColorModel (and sticker decals) live.
			units = append(units, voxUnit{
				geom:       so.Halves[h],
				colorXform: so.Xform[h].ApplyInverse,
				halfIdx:    byte(h),
			})
		}
	} else {
		units = []voxUnit{{geom: lo.Model, colorXform: nil, halfIdx: 0}}
	}

	// Per-color correction (brightness/contrast/saturation + warp pins),
	// applied to every sampled color inside the cellslicer so color-aware
	// segmentation, dither, and the "Show sampled colors" debug view all
	// see the corrected colors — there is no stage that uses the raw
	// colors. nil when the correction is identity (skips the per-sample
	// call entirely).
	colorCorrect, ccErr := r.buildColorCorrect()
	if ccErr != nil {
		return nil, ccErr
	}

	// Run the cellslicer chain (slice → footprint → partition →
	// sample → adjacency) once per unit, then concatenate. The
	// global cell index is the position in the flattened CellSlabs
	// (unit 0 first), which matches CellSamples and the neighbor
	// graph. Neighbor indices from unit N are shifted by the count
	// of cells already emitted; halves never share adjacency edges
	// (they are physically separate on the bed).
	var (
		slabs           []cellslicer.Slab
		samples         []cellslicer.CellSample
		globalNeighbors [][]voxel.Neighbor
		agg             cellslicer.PartitionStats
	)
	for ui, u := range units {
		// Each unit owns an equal window of the normalized bar
		// (split halves are roughly equal work; unsplit = the
		// whole bar).
		progLo := visSpanHi + ui*(progress.ScaleTotal-visSpanHi)/len(units)
		progHi := visSpanHi + (ui+1)*(progress.ScaleTotal-visSpanHi)/len(units)
		hv, herr := r.sliceSampleHalf(u.geom, colorModel, spatial, colorBVH, stickerModel, stickerSI, decals, baseColorOverride, u.colorXform, colorCorrect, u.halfIdx, cellSizeForSlab, firstLayerH, layerH, stage, progLo, progHi)
		if herr != nil {
			return nil, herr
		}
		cellOffset := len(samples)
		slabOffset := len(slabs)
		// Renumber this unit's slabs and samples from unit-local to
		// global indices. Slab.Index and CellSample.SlabIdx must
		// both address the flattened CellSlabs list, or anything
		// indexing slabs[SlabIdx] (debug cell dumps) and any
		// Layer-keyed adjacency (ActiveCell.Layer → BuildNeighbors,
		// FloydSteinberg's layer sort) would collide half 1's cells
		// onto half 0's slabs.
		for i := range hv.slabs {
			hv.slabs[i].Index = slabOffset + i
		}
		for i := range hv.samples {
			hv.samples[i].SlabIdx += slabOffset
		}
		slabs = append(slabs, hv.slabs...)
		samples = append(samples, hv.samples...)
		for _, nbrs := range hv.neighbors {
			if cellOffset == 0 {
				// First unit (and the whole unsplit graph): indices
				// are already global, so reuse the rows as-is.
				globalNeighbors = append(globalNeighbors, nbrs)
				continue
			}
			shifted := make([]voxel.Neighbor, len(nbrs))
			for k, n := range nbrs {
				shifted[k] = voxel.Neighbor{Idx: n.Idx + cellOffset, Weight: n.Weight}
			}
			globalNeighbors = append(globalNeighbors, shifted)
		}
		agg.RawRing += hv.stats.RawRing
		agg.RawHex += hv.stats.RawHex
		agg.Final += hv.stats.Final
	}
	nCells := len(samples)

	// Build ActiveCells: one per visible cell. Hidden
	// (Alpha == false) cells are dropped so palette selection
	// and dither operate only on visible color. cellToVisible
	// maps global cell index → visible index, used to reindex
	// the adjacency graph below.
	cells := make([]voxel.ActiveCell, 0, len(samples))
	visibleToCell := make([]int, 0, len(samples))
	cellToVisible := make([]int, len(samples))
	for i := range cellToVisible {
		cellToVisible[i] = -1
	}
	for gi, s := range samples {
		if !s.Alpha {
			continue
		}
		cellToVisible[gi] = len(cells)
		visibleToCell = append(visibleToCell, gi)
		cells = append(cells, voxel.ActiveCell{
			Grid:  0,
			Col:   s.CellIdx,
			Row:   0,
			Layer: s.SlabIdx,
			Cx:    s.Centroid[0],
			Cy:    s.Centroid[1],
			Cz:    s.Centroid[2],
			Color: s.Color,
			Area:  s.Area,
		})
	}

	// Cut-face detection (Split only), over ALL cells — visible AND
	// hidden. A cut face is the new interior surface the split exposes;
	// because it's interior to the original model, the visibility test
	// marks most of it hidden (Alpha == false), so those cells are
	// dropped from `cells` above and never dithered. The Clip stage
	// flat-fills the hidden cut-face cells with one filament (the seam
	// you see on reassembly is the thin VISIBLE rim of the cut face,
	// which dithers normally). A cell is on the cut face when its
	// printed-surface normal aligns with the cut-plane normal AND its
	// centroid lies on the plane, both in the original-mesh frame the
	// plane lives in: s.Normal is already in that frame; the centroid is
	// bed-space, so map it back with the half's inverse layout
	// transform. CutFace is indexed parallel to CellSamples (global),
	// not to the visible `cells`.
	var cutFace []bool
	if so.Enabled {
		cutN := [3]float32{float32(so.CutNormal[0]), float32(so.CutNormal[1]), float32(so.CutNormal[2])}
		cutD := float32(so.CutPlaneD)
		// The centroid sits at the slab's mid-Z, up to ~half a slab off
		// the plane; 1.5×layerH absorbs that (and the tilted case, where
		// the off-plane error is bounded by the slab thickness) while
		// staying tight enough not to catch surfaces a layer or two away.
		cutEps := 1.5 * layerH
		// Connector pocket/peg cylinders are part of the cut face too,
		// but their walls are perpendicular to the cut normal (so they
		// fail the normal-alignment test) and their floors sit DepthMM
		// behind the plane (so they fail the on-plane distance test). Mark
		// any cell whose centroid lands inside a connector cylinder as
		// cut-face directly, so the recessed pocket / protruding peg gets
		// the flat fill instead of a dithered ring. Margins of one cell
		// pitch (radial) and cutEps (axial) absorb the cell discretisation.
		radMargin := cellSizeUpper
		cutFace = make([]bool, len(samples))
		nConn := 0
		for gi, s := range samples {
			pc := so.Xform[s.HalfIdx].ApplyInverse(s.Centroid)
			// On-plane cut face: surface normal aligned with the cut
			// normal AND centroid on the plane (original-mesh frame). A
			// cap cell whose Normal is zero (along-normal sampling found no
			// geom face in range) fails this test and is only recovered by
			// the connector check below — an inherited sampling limit, not
			// introduced here.
			nd := s.Normal[0]*cutN[0] + s.Normal[1]*cutN[1] + s.Normal[2]*cutN[2]
			if nd < 0 {
				nd = -nd
			}
			d := pc[0]*cutN[0] + pc[1]*cutN[1] + pc[2]*cutN[2] - cutD
			if d < 0 {
				d = -d
			}
			if nd >= 0.9 && d <= cutEps {
				cutFace[gi] = true
				continue
			}
			// Connector-cylinder membership: within Radius of the cylinder
			// axis AND within Axial of the plane along the normal. `along`
			// is the signed distance from the plane along cutN (unit), so
			// the squared distance to the axis is |Δ|² − along².
			for _, c := range so.Connectors {
				dx := pc[0] - float32(c.Center[0])
				dy := pc[1] - float32(c.Center[1])
				dz := pc[2] - float32(c.Center[2])
				along := dx*cutN[0] + dy*cutN[1] + dz*cutN[2]
				axial := along
				if axial < 0 {
					axial = -axial
				}
				if axial > float32(c.Axial)+cutEps {
					continue
				}
				radial2 := dx*dx + dy*dy + dz*dz - along*along
				rLim := float32(c.Radius) + radMargin
				if radial2 <= rLim*rLim {
					cutFace[gi] = true
					nConn++
					break
				}
			}
		}
		if len(so.Connectors) > 0 {
			// nConn counts cells the connector test recovered (cells already
			// caught by the on-plane test above `continue` before reaching
			// here, so they're not double-counted).
			plog.Printf("  Cut-face: %d cells recovered via connector cylinders (across %d connector site(s))", nConn, len(so.Connectors))
		}
	}
	visibleNeighbors := make([][]voxel.Neighbor, len(cells))
	nEdges := 0
	for gi, nbrs := range globalNeighbors {
		vi := cellToVisible[gi]
		if vi < 0 {
			continue
		}
		out := visibleNeighbors[vi]
		for _, n := range nbrs {
			vj := cellToVisible[n.Idx]
			if vj < 0 {
				continue
			}
			out = append(out, voxel.Neighbor{Idx: vj, Weight: n.Weight})
		}
		visibleNeighbors[vi] = out
		nEdges += len(out)
	}

	plog.Printf("  Cellslicer: %d units, %d slabs, %d cells (%d visible), %d adj-edges; cellSize=%.3f/%.3fmm (layer0/upper) layerH=%.3fmm",
		len(units), len(slabs), nCells, len(cells), nEdges/2,
		cellSizeLayer0, cellSizeUpper, layerH)

	// agg accumulates per-slab partition stats across all units.
	// RawRing+RawHex are the pre-clip generator output; Final is the
	// surviving cell count after each raw cell is Clipper-clipped to
	// its region (empty intersections are never emitted). The gap
	// between RawRing+RawHex and Final is cells that clipped to
	// nothing.
	plog.Printf("  Partition: ring=%d hex=%d final=%d",
		agg.RawRing, agg.RawHex, agg.Final)

	return &voxelizeOutput{
		Cells:         cells,
		CellSlabs:     slabs,
		CellSamples:   samples,
		Neighbors:     visibleNeighbors,
		VisibleToCell: visibleToCell,
		CutFace:       cutFace,
		LayerH:        layerH,
		CellSize:      cellSizeUpper,
	}, nil
}

// halfVoxels is one work unit's cellslicer output, before the global
// visible-cell / adjacency-reindex step Voxelize does across units.
// neighbors is indexed by the unit-local global cell index (parallel
// to samples and to the flattened slabs[*].Cells).
type halfVoxels struct {
	slabs     []cellslicer.Slab
	samples   []cellslicer.CellSample
	neighbors [][]voxel.Neighbor
	stats     cellslicer.PartitionStats
}

// sampleBufs holds the per-worker scratch buffers for one cellslicer
// sampling goroutine: color indexes ColorModel for base color, sticker
// indexes the sticker substrate for the decal lookup (nil when no
// stickers were placed). Kept per worker so the SampleSlab inner loop
// never allocates.
type sampleBufs struct {
	color   *voxel.SearchBuf
	sticker *voxel.SearchBuf
	geom    *voxel.SearchBuf
}

// computeFaceVisibility classifies every face of model as exterior-
// visible or hidden (see voxel.RayBVH.FaceVisible) in parallel. The
// result feeds SpatialIndex.FaceVisible so cell color sampling prefers
// surfaces that can be seen from outside the model. prog receives
// per-chunk ticks, which doubles as the stage heartbeat for stall
// detection.
// The returned RayBVH (over model) is reused by the cellslicer for
// along-normal color sampling, so it is built once here.
func computeFaceVisibility(ctx context.Context, model *loader.LoadedModel, prog func(done, total int)) (*voxel.RayBVH, []bool, error) {
	n := len(model.Faces)
	if n == 0 {
		return nil, nil, nil
	}
	t0 := time.Now()
	bvh, err := voxel.BuildRayBVH(ctx, model)
	if err != nil {
		return nil, nil, err
	}
	vis := make([]bool, n)
	const chunk = 2048
	nChunks := (n + chunk - 1) / chunk
	workers := runtime.NumCPU()
	if workers < 1 {
		workers = 1
	}
	if workers > nChunks {
		workers = nChunks
	}
	var done, nVisible atomic.Int64
	err = runParallel(ctx, workers, nChunks, nil, func(i int, _ any) {
		lo := i * chunk
		hi := lo + chunk
		if hi > n {
			hi = n
		}
		nv := 0
		for fi := lo; fi < hi; fi++ {
			if bvh.FaceVisible(fi) {
				vis[fi] = true
				nv++
			}
		}
		nVisible.Add(int64(nv))
		prog(int(done.Add(1)), nChunks)
	})
	if err != nil {
		return nil, nil, err
	}
	plog.Printf("  Visibility: %d/%d faces exterior-visible (%.1fs)",
		nVisible.Load(), n, time.Since(t0).Seconds())
	return bvh, vis, nil
}

// sliceSampleHalf runs slice → footprint → partition → sample →
// adjacency on one geometry mesh. geom is sliced in its own coordinate
// frame; colorModel + spatial are the shared (original-coords) color
// source, and colorXform maps each sample point from geom's frame back
// into colorModel's frame (nil = identity). halfIdx is stamped onto
// every emitted slab and sample. See docs/split-cellslicer.md.
//
// stage + [progLo, progHi] is this unit's window of the normalized
// Voxelize progress bar (see progress.ScaleTotal); sub-phases tick
// inside it weighted by rough wall-clock share.
func (r *pipelineRun) sliceSampleHalf(
	geom, colorModel *loader.LoadedModel,
	spatial *voxel.SpatialIndex,
	colorBVH *voxel.RayBVH,
	stickerModel *loader.LoadedModel,
	stickerSI *voxel.SpatialIndex,
	decals []*voxel.StickerDecal,
	override voxel.BaseColorOverride,
	colorXform func([3]float32) [3]float32,
	colorCorrect func([3]uint8) [3]uint8,
	halfIdx byte,
	cellSizeForSlab func(int) float32,
	firstLayerH, layerH float32,
	stage *progress.Stage,
	progLo, progHi int,
) (halfVoxels, error) {
	// Sub-phase weights (percent of this unit's window). Rough
	// wall-clock shares — good enough for a smooth bar, not a timing
	// claim; the plog line below reports the real per-phase seconds.
	pct := func(p int) int { return progLo + (progHi-progLo)*p/100 }
	progSlice := stage.Span(pct(0), pct(20))
	progFp := stage.Span(pct(20), pct(35))
	progSlab := stage.Span(pct(35), pct(90))
	progAdj := stage.Span(pct(90), pct(100))

	// Snap cell-gen's geometry to the same 1µm grid the clip's
	// DedupVertsByPosition (quant.go) uses. Cell-to-slab assignment bins
	// surface triangles by their TRUE Z (SlabSurfaceFootprints →
	// slabIndexForZ on geom.Vertices), while the clip's per-slab SplitByPlane
	// bins the QUANTIZED geometry. Near an off-grid slab plane (planes carry a
	// sub-µm offset, see SlabBoundaryPlanesFirst) the two disagree in a
	// ~|f-0.5|µm band, so a slab ends up owning surface — after the split —
	// whose cells were assigned to the neighbour slab. That surface is clipped
	// by neither and shows as a white hole on nominally-flat tops. Snapping
	// here makes both stages bin identical Z, so the assignment agrees.
	//
	// Cloned so the shared (cached) so.Halves / lo.Model stays pristine for
	// the clip, which snaps its own copy to the same grid via
	// DedupVertsByPosition — both independently reach bit-identical positions.
	// Snap-only (no vertex merge / degenerate-face drop): per-vertex Z is what
	// the slab assignment turns on, and that already matches the clip.
	if len(geom.Vertices) > 0 {
		snapped := make([][3]float32, len(geom.Vertices))
		for i, v := range geom.Vertices {
			snapped[i] = cellslicer.Snap(v)
		}
		clone := *geom
		clone.Vertices = snapped
		geom = &clone
	}

	tSlice := time.Now()
	zMin, zMax := modelZRange(geom)
	if zMax <= zMin {
		return halfVoxels{}, fmt.Errorf("cellslicer: degenerate Z range")
	}
	planes := cellslicer.SlabBoundaryPlanesFirst(zMin, zMax, firstLayerH, layerH)
	layers := cellslicer.SliceMeshProgress(r.ctx, geom, planes, progSlice)
	if err := r.checkCancel(); err != nil {
		return halfVoxels{}, err
	}
	nSlabs := len(layers) - 1
	if nSlabs < 1 {
		return halfVoxels{}, fmt.Errorf("cellslicer: no slabs produced")
	}
	sliceElapsed := time.Since(tSlice).Seconds()

	nWorkers := runtime.NumCPU()
	if nWorkers < 1 {
		nWorkers = 1
	}
	if nWorkers > nSlabs {
		nWorkers = nSlabs
	}

	// Footprint phase: compute the planar footprint for every slab up
	// front. Used twice each — once for the slab itself and once when
	// its neighbours look at it to decide where caps lie.
	tFp := time.Now()
	// Interior-face footprints recover thin horizontal sheets (e.g. an
	// alpha-wrapped single-surface roof, ~0.03 mm) that lie wholly
	// between two slab planes and so contribute nothing to the bounding-
	// plane slices ComputeFootprint uses. Unioned into the slab footprint
	// below, they give cap detection the sheet's surface. Gated by an
	// advanced opt-out for A/B timing.
	var interiorFps []*cellslicer.Footprint
	if !r.opts.NoInteriorFaceFootprint {
		var ifpErr error
		interiorFps, ifpErr = cellslicer.InteriorHorizontalFootprints(r.ctx, geom, planes)
		if ifpErr != nil {
			return halfVoxels{}, ifpErr
		}
	}
	surfaceFps, surfDrop, sfpErr := cellslicer.SlabSurfaceFootprints(r.ctx, geom, planes)
	if sfpErr != nil {
		return halfVoxels{}, sfpErr
	}
	// Near-vertical in-band surface as thin strips: SlabSurfaceFootprints
	// drops it (zero-area projection), but it is still surface the cells
	// must enclose. Feeds only the own-surface term of the buried test.
	wallStrips, wsErr := cellslicer.SlabWallStrips(r.ctx, geom, planes, cellslicer.WallStripHalfWidthMM)
	if wsErr != nil {
		return halfVoxels{}, wsErr
	}
	if err := r.checkCancel(); err != nil {
		return halfVoxels{}, err
	}
	if surfDrop.Dropped > 0 {
		// The surface-projection stage discards near-vertical wall slices
		// whose XY projection is a degenerate sliver (see triBandXYPath).
		// Logged so the drop is never silent. minPx is the smallest dither
		// pixel across the model; a vertical wall's discarded slices are
		// collinear (~0 area), so a discard whose area rivals a pixel is the
		// breadcrumb that the filter may have eaten real coverage — flagged
		// loudly here so a future surface hole points straight at this stage
		// instead of costing a blind bisect.
		minCS := cellSizeForSlab(0)
		for i := 1; i < nSlabs; i++ {
			if cs := cellSizeForSlab(i); cs < minCS {
				minCS = cs
			}
		}
		minPx := (minCS / 4) * (minCS / 4)
		plog.Printf("  Surface footprint: dropped %d/%d near-vertical slivers (Σarea %.4g mm², max single %.4g mm², pixel %.4g mm²)",
			surfDrop.Dropped, surfDrop.Considered, surfDrop.AreaSum, surfDrop.AreaMax, minPx)
		if surfDrop.AreaMax > minPx {
			plog.Printf("  WARNING: a dropped surface sliver (%.4g mm²) exceeded one dither pixel (%.4g mm²); if the output shows surface holes, suspect the triBandXYPath degeneracy filter",
				surfDrop.AreaMax, minPx)
		}
	}
	footprints := make([]*cellslicer.Footprint, nSlabs)
	capFps := make([]*cellslicer.Footprint, nSlabs)
	ownSurfaceFootprints := make([]*cellslicer.Footprint, nSlabs)
	var fpDone atomic.Int64
	fpErr := runParallel(r.ctx, nWorkers, nSlabs, nil, func(i int, _ any) {
		defer func() { progFp(int(fpDone.Add(1)), nSlabs) }()
		// capFp = bounding-plane footprint (zBot/zTop contours + interior
		// horizontal sheets) — feeds the cap/buried-wall neighbour test.
		capFp := cellslicer.ComputeFootprint(layers[i].Loops, layers[i+1].Loops)
		// interiorFps, when present, is sized to nSlabs (== len(planes)-1
		// == len(layers)-1); the length guard makes that invariant
		// explicit rather than load-bearing.
		if interiorFps != nil && i < len(interiorFps) && interiorFps[i] != nil {
			capFp = cellslicer.FootprintUnion(capFp, interiorFps[i])
		}
		capFps[i] = capFp
		// covFp = capFp ∪ in-band surface projection. Stored as the slab
		// Footprint and used for all coverage/tiling (band, seeds, clip).
		footprints[i] = capFp
		var sfp *cellslicer.Footprint
		if surfaceFps != nil && i < len(surfaceFps) {
			sfp = surfaceFps[i]
		}
		if sfp != nil {
			footprints[i] = cellslicer.FootprintUnion(capFp, sfp)
		}
		// Own in-band surface (see the partition call below): sloped
		// slices ∪ wholly-in-band horizontals ∪ near-vertical wall strips.
		// nil when the slab has none, which keeps the neighbour-only
		// buried test.
		var own *cellslicer.Footprint
		for _, parts := range [][]*cellslicer.Footprint{surfaceFps, interiorFps, wallStrips} {
			if i >= len(parts) || parts[i] == nil {
				continue
			}
			if own == nil {
				own = parts[i]
			} else {
				own = cellslicer.FootprintUnion(own, parts[i])
			}
		}
		ownSurfaceFootprints[i] = own
	})
	if fpErr != nil {
		return halfVoxels{}, fpErr
	}
	fpElapsed := time.Since(tFp).Seconds()

	// Spatial index over the geom (printed-surface) mesh, used by
	// SampleSlab to read each cell's local outward normal that aims the
	// inward color-sampling ray (see cellslicer.cellOrient /
	// voxel.SampleAlongNormal). Immutable post-construction, shared by
	// all workers. Skipped when colorBVH is nil (degenerate 0-face color
	// model): SampleAlongNormal would fall back to nearest-face for every
	// cell, so the index and its per-cell normal queries would be pure
	// waste.
	var geomSI *voxel.SpatialIndex
	if colorBVH != nil {
		geomSI = voxel.NewSpatialIndex(geom, cellSizeForSlab(0))
	}

	// Per-slab phase: partition + sample. Each worker writes only its
	// own slabs[i] / perSlabSamples[i] slots, so no locks are needed.
	tSlab := time.Now()
	var partitionNs, sampleNs, slabDone atomic.Int64
	slabs := make([]cellslicer.Slab, nSlabs)
	perSlabSamples := make([][]cellslicer.CellSample, nSlabs)
	perSlabStats := make([]cellslicer.PartitionStats, nSlabs)
	var coverAreas, cellAreas, fpAreas []float64
	if debugCover {
		coverAreas = make([]float64, nSlabs)
		cellAreas = make([]float64, nSlabs)
		fpAreas = make([]float64, nSlabs)
	}
	slabErr := runParallel(r.ctx, nWorkers, nSlabs, func(workerID int) any {
		b := &sampleBufs{color: voxel.NewSearchBuf(len(colorModel.Faces))}
		if stickerModel != nil {
			// The decal lookup indexes stickerModel's faces, so its
			// SearchBuf must be sized to stickerModel — it can differ
			// (subdivided clone / wrap) from colorModel.
			b.sticker = voxel.NewSearchBuf(len(stickerModel.Faces))
		}
		if geomSI != nil {
			// Per-worker scratch for the per-cell geom-normal lookup that
			// aims the along-normal color ray. Only needed when geomSI was
			// built (colorBVH non-nil).
			b.geom = voxel.NewSearchBuf(len(geom.Faces))
		}
		return b
	}, func(i int, state any) {
		bufs := state.(*sampleBufs)
		buf := bufs.color
		t0 := time.Now()
		// PartitionSlabAnalytic takes this slab's COVERAGE footprint
		// (footprints[i], the in-band silhouette) for band/ring/clip, and
		// the neighbours' bounding-plane CAP footprints (capFps[i±1], or
		// nil at the top/bottom) for the buried-wall test. It emits ring
		// cells along the lateral band, hex cells only where the neighbour
		// cap cross-sections leave interior surface exposed (caps).
		var fpBelow, fpAbove *cellslicer.Footprint
		if i > 0 {
			fpBelow = capFps[i-1]
		}
		if i+1 < nSlabs {
			fpAbove = capFps[i+1]
		}
		cs := cellSizeForSlab(i)
		// ownSurface = every piece of surface inside this slab's band:
		// surfaceFps holds the in-band slices of sloped and plane-crossing
		// triangles, interiorFps the wholly-in-band near-horizontal ones
		// (SlabSurfaceFootprints skips exactly those), wallStrips the
		// near-vertical slices SlabSurfaceFootprints drops as slivers.
		// The partitioner never treats it as buried, so a thin air slot or
		// recess between solid neighbour slabs still gets cells.
		ownSurface := ownSurfaceFootprints[i]
		var cells []cellslicer.Cell
		var coverTarget *cellslicer.Footprint
		var stats cellslicer.PartitionStats
		if r.opts.ColorAwareCells {
			// Colour-aware partition: segment this slab's surface shell by
			// colour and tile each monochrome region independently so cell
			// boundaries land on colour boundaries. The sampler reads the
			// printed-surface colour at a slab-plane point exactly as
			// SampleSlab does per cell (along the surface normal), reusing
			// this worker's scratch buffers (sequential, not concurrent).
			midZ := 0.5 * (planes[i] + planes[i+1])
			slabThick := planes[i+1] - planes[i]
			sample := func(x, y float32) ([3]uint8, bool) {
				return cellslicer.SampleSurfaceColor(x, y, midZ, slabThick, cs,
					colorModel, spatial, 0, decals, stickerModel, stickerSI, bufs.sticker,
					override, colorXform, buf, geom, geomSI, bufs.geom, colorBVH, colorCorrect)
			}
			cells, coverTarget, stats = cellslicer.PartitionSlabAnalyticColor(footprints[i], fpBelow, fpAbove, ownSurface, cs, r.opts.ColorRegionContrast, sample)
		} else {
			cells, coverTarget, stats = cellslicer.PartitionSlabAnalytic(footprints[i], fpBelow, fpAbove, ownSurface, cs)
		}
		perSlabStats[i] = stats
		if debugCover {
			var cellA float64
			for ci := range cells {
				cellA += polyArea2D(cells[ci].Outer)
			}
			coverAreas[i] = footprintArea(coverTarget)
			cellAreas[i] = cellA
			fpAreas[i] = footprintArea(footprints[i])
		}
		slabs[i] = cellslicer.Slab{
			Index:       i,
			HalfIdx:     halfIdx,
			ZBot:        planes[i],
			ZTop:        planes[i+1],
			BotLayer:    &layers[i],
			TopLayer:    &layers[i+1],
			Footprint:   footprints[i],
			CoverTarget: coverTarget,
			Cells:       cells,
		}
		t1 := time.Now()
		partitionNs.Add(int64(t1.Sub(t0)))
		perSlabSamples[i] = cellslicer.SampleSlab(&slabs[i], i, colorModel, spatial, cs, 0, decals, stickerModel, stickerSI, override, colorXform, buf, bufs.sticker, geom, geomSI, bufs.geom, colorBVH, colorCorrect, r.opts.RejectColorOutliers)
		sampleNs.Add(int64(time.Since(t1)))
		progSlab(int(slabDone.Add(1)), nSlabs)
	})
	if slabErr != nil {
		return halfVoxels{}, slabErr
	}
	slabElapsed := time.Since(tSlab).Seconds()

	if debugCover {
		type cov struct {
			i                         int
			fpA, coverA, cellA, defic float64
		}
		var rows []cov
		var totCover, totCell float64
		for i := 0; i < nSlabs; i++ {
			d := coverAreas[i] - cellAreas[i]
			totCover += coverAreas[i]
			totCell += cellAreas[i]
			if d > 1e-4 {
				rows = append(rows, cov{i, fpAreas[i], coverAreas[i], cellAreas[i], d})
			}
		}
		sort.Slice(rows, func(a, b int) bool { return rows[a].defic > rows[b].defic })
		plog.Printf("  [cover-report] Σcover=%.2f mm² Σcell=%.2f mm² total deficit=%.2f mm² (%.2f%%), %d slabs under-tiled",
			totCover, totCell, totCover-totCell, 100*(totCover-totCell)/maxf64(totCover, 1e-9), len(rows))
		for k := 0; k < len(rows) && k < 12; k++ {
			r := rows[k]
			plog.Printf("    slab %d Z=[%.2f..%.2f]: fp=%.3f cover=%.3f cell=%.3f deficit=%.3f mm² (%.1f%% of cover)",
				r.i, planes[r.i], planes[r.i+1], r.fpA, r.coverA, r.cellA, r.defic, 100*r.defic/maxf64(r.coverA, 1e-9))
		}
	}

	probeHolesIfEnabled(slabs, geom, planes, capFps, surfaceFps, interiorFps, int(halfIdx))
	probeSurfaceBeyondFootprint(geom, planes, capFps, surfaceFps, int(halfIdx))

	reportOverlapsIfEnabled(slabs, cellSizeForSlab)

	nCells := 0
	for i := range slabs {
		nCells += len(slabs[i].Cells)
	}
	samples := make([]cellslicer.CellSample, 0, nCells)
	for i := range perSlabSamples {
		samples = append(samples, perSlabSamples[i]...)
	}

	// Adjacency phase, within this unit only. Within-slab is fully
	// independent per slab. Cross-slab pair (i,i+1) writes to both
	// slabs' neighbor rows, so we split pairs into even/odd parities to
	// keep the two phases lock-free.
	tAdj := time.Now()
	globalOffsets := cellslicer.SlabGlobalOffsets(slabs)
	neighbors := make([][]voxel.Neighbor, globalOffsets[nSlabs])
	// Progress ticks cover the within-slab pass only; the cross-slab
	// parity passes below are a small tail of the phase.
	var adjDone atomic.Int64
	if err := runParallel(r.ctx, nWorkers, nSlabs, nil, func(i int, _ any) {
		cellslicer.AddWithinSlabAdjacency(&slabs[i], globalOffsets[i], cellSizeForSlab(i), 0, neighbors)
		progAdj(int(adjDone.Add(1)), nSlabs)
	}); err != nil {
		return halfVoxels{}, err
	}
	for parity := 0; parity < 2; parity++ {
		pairs := make([]int, 0, nSlabs/2+1)
		for i := parity; i < nSlabs-1; i += 2 {
			pairs = append(pairs, i)
		}
		if err := runParallel(r.ctx, nWorkers, len(pairs), nil, func(k int, _ any) {
			i := pairs[k]
			cellslicer.AddCrossSlabAdjacency(&slabs[i], globalOffsets[i], &slabs[i+1], globalOffsets[i+1], neighbors)
		}); err != nil {
			return halfVoxels{}, err
		}
	}
	adjElapsed := time.Since(tAdj).Seconds()

	var agg cellslicer.PartitionStats
	for _, s := range perSlabStats {
		agg.RawRing += s.RawRing
		agg.RawHex += s.RawHex
		agg.Final += s.Final
	}
	partitionCPU := time.Duration(partitionNs.Load()).Seconds()
	sampleCPU := time.Duration(sampleNs.Load()).Seconds()
	plog.Printf("  Cellslicer half %d: %d slabs, %d cells; slice=%.2fs fp=%.2fs slab=%.2fs [partCPU=%.2fs sampCPU=%.2fs] adj=%.2fs (workers=%d)",
		halfIdx, nSlabs, nCells, sliceElapsed, fpElapsed, slabElapsed, partitionCPU, sampleCPU, adjElapsed, nWorkers)

	return halfVoxels{slabs: slabs, samples: samples, neighbors: neighbors, stats: agg}, nil
}

// modelZRange returns the min and max Z over a model's vertices.
func modelZRange(m *loader.LoadedModel) (zMin, zMax float32) {
	if len(m.Vertices) == 0 {
		return
	}
	zMin = m.Vertices[0][2]
	zMax = m.Vertices[0][2]
	for _, v := range m.Vertices {
		if v[2] < zMin {
			zMin = v[2]
		}
		if v[2] > zMax {
			zMax = v[2]
		}
	}
	return
}

// buildColorCorrect assembles the per-color correction applied to every
// sampled color during Voxelize: brightness/contrast/saturation followed by
// the warp pins (see voxel.ColorTransform). Returns nil when the correction
// is identity (no adjustment, no pins) so the sampler can skip it. This
// replaces the former StageColorAdjust + StageColorWarp post-voxelize stages
// — folding the math into sampling means segmentation and the debug view
// also see corrected colors, and removes the warp/voxelize cache-desync.
func (r *pipelineRun) buildColorCorrect() (func([3]uint8) [3]uint8, error) {
	adj := voxel.ColorAdjustment{
		Brightness: r.opts.Brightness,
		Contrast:   r.opts.Contrast,
		Saturation: r.opts.Saturation,
	}
	pins := make([]voxel.ColorWarpPin, len(r.opts.WarpPins))
	for i, p := range r.opts.WarpPins {
		src, perr := palette.ParsePalette([]string{p.SourceHex})
		if perr != nil {
			return nil, fmt.Errorf("warp pin %d source: %w", i, perr)
		}
		tgt, perr := palette.ParsePalette([]string{p.TargetHex})
		if perr != nil {
			return nil, fmt.Errorf("warp pin %d target: %w", i, perr)
		}
		pins[i] = voxel.ColorWarpPin{Source: src[0], Target: tgt[0], Sigma: p.Sigma}
	}
	ct, err := voxel.NewColorTransform(adj, pins)
	if err != nil {
		return nil, err
	}
	if ct.IsIdentity() {
		return nil, nil
	}
	return ct.Apply, nil
}

// runPalette is StagePalette's body (see stageDefs).
func (r *pipelineRun) runPalette() (any, error) {
	vo, err := r.Voxelize()
	if err != nil {
		return nil, err
	}
	stage := progress.BeginStage(r.tracker, stageNames[StagePalette], false, 0)
	defer stage.Done()

	pcfg, perr := buildPaletteConfig(r.opts)
	if perr != nil {
		return nil, perr
	}
	// An unresolvable inventory collection leaves pcfg.Inventory empty on
	// purpose (see buildPaletteConfig). Drop the slots we can't fill so
	// ResolvePalette takes its "no remaining slots" path and returns the
	// locked colors, instead of erroring on the empty inventory. RunCached
	// has already warned the user — it does so outside this cached stage so
	// the notice survives a palette cache hit.
	if r.opts.InventoryUnavailable && len(pcfg.Inventory) == 0 {
		if len(pcfg.Locked) == 0 {
			return nil, fmt.Errorf("inventory collection %q not found and no palette colors are locked; "+
				"pick an available collection or lock the colors to print with", r.opts.InventoryCollection)
		}
		pcfg.NumColors = len(pcfg.Locked)
	}
	if pcfg.NumColors > export3mf.MaxFilaments {
		return nil, fmt.Errorf("palette has %d colors but max supported is %d", pcfg.NumColors, export3mf.MaxFilaments)
	}
	// Voxelize already applied the color correction to each cell's color
	// (see buildColorCorrect), so these are the corrected colors.
	cells := make([]voxel.ActiveCell, len(vo.Cells))
	copy(cells, vo.Cells)
	ditherMode := r.opts.Dither
	pal, palTDs, palLabels, palDisplay, perr := voxel.ResolvePalette(r.ctx, cells, pcfg, ditherMode != "none", r.tracker)
	if perr != nil {
		return nil, perr
	}
	if palDisplay != "" {
		plog.Printf("%s", palDisplay)
	}
	if len(pal) == 0 {
		return nil, fmt.Errorf("no palette colors")
	}
	if r.opts.ColorSnap > 0 {
		if serr := voxel.SnapColors(r.ctx, cells, pal, r.opts.ColorSnap); serr != nil {
			return nil, serr
		}
		plog.Printf("  Snapped cell colors toward palette by delta E %.1f", r.opts.ColorSnap)
	}
	// Designate the infill filament and swap it to palette index 0. The
	// slicer prints all infill/interior/walls with filament 1 (= palette[0]),
	// so slot 0 must be a deliberate choice — the most-opaque filament under a
	// translucent surface, a user override, or the legacy most-used color —
	// not an accident of locked-color ordering. See designateInfill.
	var counts []int
	if len(pal) > 1 {
		assigns, aerr := voxel.AssignColors(r.ctx, cells, pal)
		if aerr != nil {
			return nil, aerr
		}
		counts = make([]int, len(pal))
		for _, a := range assigns {
			counts[a]++
		}
	}
	infill := designateInfill(pal, palTDs, counts, r.opts.InfillFilamentHex, r.opts.HonorTD, len(pcfg.Locked) > 0)
	if infill != 0 {
		pal[0], pal[infill] = pal[infill], pal[0]
		palLabels[0], palLabels[infill] = palLabels[infill], palLabels[0]
		palTDs[0], palTDs[infill] = palTDs[infill], palTDs[0]
	}
	// Invariant from here on: palette index 0 IS the infill filament.
	if len(pal) > 0 {
		lbl := ""
		if len(palLabels) > 0 {
			lbl = palLabels[0]
		}
		plog.Printf("  Infill filament: #%02X%02X%02X %s (TD %.2f)",
			pal[0][0], pal[0][1], pal[0][2], lbl, palTDs[0])
	}
	return &paletteOutput{
		Palette:       pal,
		PaletteTDs:    palTDs,
		PaletteLabels: palLabels,
		InfillIndex:   infill,
		Cells:         cells,
	}, nil
}

// designateInfill picks which palette entry should become the infill filament
// (palette index 0, by the "palette[0] = infill" invariant) and returns its
// index — the caller swaps that entry to slot 0.
//
// colors/tds are parallel; counts is the per-color cell-usage tally (from
// voxel.AssignColors) or nil when unavailable; overrideHex is the user's forced
// "#RRGGBB" choice ("" = auto); honorTD mirrors Options.HonorTD; hasLocked is
// true when the palette has user-locked colors.
//
// Rules, in order:
//  1. If overrideHex names a palette entry (case-insensitively), designate it.
//  2. Else if honorTD and the (normalized) TDs are not all equal, designate the
//     lowest-TD (most opaque) entry so the interior shows through translucent
//     surface filaments as the least-tinting color. Tie-break: most-used, then
//     lowest index.
//  3. Else (uniform TDs or honorTD off) preserve legacy behavior exactly: with
//     locked colors, keep index 0 (no swap); otherwise the most-used entry.
func designateInfill(colors [][3]uint8, tds []float32, counts []int, overrideHex string, honorTD, hasLocked bool) int {
	if len(colors) == 0 {
		return 0
	}
	// 1. Explicit user override wins when it names a palette entry.
	if overrideHex != "" {
		if idx := paletteIndexByHex(colors, overrideHex); idx >= 0 {
			return idx
		}
	}
	// mostUsed returns the most-used index among candidates, tie-breaking on
	// lowest index. With counts nil it degrades to the lowest candidate index.
	mostUsed := func(cands []int) int {
		best := cands[0]
		for _, i := range cands[1:] {
			if counts != nil && i < len(counts) && best < len(counts) && counts[i] > counts[best] {
				best = i
			}
		}
		return best
	}
	// 2. HonorTD + non-uniform TDs: designate the most opaque (lowest TD).
	if honorTD {
		norm := make([]float32, len(colors))
		uniform := true
		for i := range colors {
			if i < len(tds) {
				norm[i] = normInfillTD(tds[i])
			}
			if norm[i] != norm[0] {
				uniform = false
			}
		}
		if !uniform {
			min := norm[0]
			for _, t := range norm {
				if t < min {
					min = t
				}
			}
			var cands []int
			for i, t := range norm {
				if t == min {
					cands = append(cands, i)
				}
			}
			return mostUsed(cands)
		}
	}
	// 3. Uniform TDs or HonorTD off: legacy designation.
	if hasLocked {
		// Locked colors present: index 0 stays the infill (no swap),
		// bit-identical to pre-feature behavior.
		return 0
	}
	all := make([]int, len(colors))
	for i := range all {
		all[i] = i
	}
	return mostUsed(all)
}

// normInfillTD normalizes a transmission distance for infill designation:
// missing/non-positive/NaN/Inf all collapse to 0 (fully opaque), so those
// entries compare equal and sort as the most opaque.
func normInfillTD(td float32) float32 {
	d := float64(td)
	if td <= 0 || math.IsNaN(d) || math.IsInf(d, 0) {
		return 0
	}
	return td
}

// paletteIndexByHex returns the index of the first palette entry whose color
// equals hex ("#RRGGBB", case-insensitive, leading '#' optional), or -1.
func paletteIndexByHex(colors [][3]uint8, hex string) int {
	want := strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(hex), "#"))
	for i, c := range colors {
		if fmt.Sprintf("%02X%02X%02X", c[0], c[1], c[2]) == want {
			return i
		}
	}
	return -1
}

// dlcCorrectionPasses is the number of localized-correction passes the
// production "dlc-d30-p7" mode runs. It pins both the Dither stage's
// progress budget (runDither) and the passes argument handed to
// voxel.DitherLocalCorrectedTuned inside ditherAssignments, so the two
// cannot drift.
const dlcCorrectionPasses = 7

// ditherAssignments dispatches opts.Dither to its matching voxel kernel and
// returns per-visible-cell palette-index assignments. It is the single
// source of truth for the dither mode → kernel mapping, shared by the
// production Dither stage (runDither) and the offline palette-search harness
// (RunPaletteSearch) so the two can never disagree about what a given mode
// does.
//
// pal and model are supplied by the caller (the layered-TD path in runDither
// pre-transforms both), and neighbors is the FULL cell-adjacency graph;
// RegionDither cutting happens here. cells, pal, model and neighbors are read
// only, so callers may share them across goroutines. The caller must have
// already short-circuited the empty-neighbor case (Phase-2 transition) to
// AssignColors — this helper assumes a usable graph and treats an unknown
// mode as the plain nearest-colour assignment.
func ditherAssignments(ctx context.Context, opts Options, cells []voxel.ActiveCell, pal [][3]uint8, model *voxel.DitherModel, neighbors [][]voxel.Neighbor, tracker progress.Tracker) ([]int32, error) {
	// RegionDither confines dithering so quantization error can't bleed
	// across a colour boundary. cut() drops adjacency edges between cells
	// whose colours differ by more than the ΔE threshold; for the
	// error-diffusion modes that alone isolates each colour region (error
	// only travels along edges). The space-filling Riemersma modes carry a
	// sliding window along a tour that jumps between cells, so they must
	// additionally run per connected component (one fresh tour/window per
	// region) — see DitherPerComponent.
	regionDither := opts.RegionDither
	cut := func(nb [][]voxel.Neighbor) [][]voxel.Neighbor {
		if regionDither {
			return voxel.CutNeighborsByColor(cells, nb, opts.RegionDitherDeltaE)
		}
		return nb
	}
	switch opts.Dither {
	case "dlc-d30-p7":
		// Iterated dizzy dither with localized stranded-drop
		// correction: each pass spreads the residuals a stranded
		// cell would otherwise drop onto its own neighbors, so the
		// fix stays where the error arose. Damped γ=0.3 over 7
		// passes — won the 2026-07 CSF perceptual election (see
		// tests/ditherrank). dlcCorrectionPasses pins the budget to
		// this pass count.
		return voxel.DitherLocalCorrectedTuned(ctx, cells, pal, model, cut(neighbors), tracker, 0.3, dlcCorrectionPasses)
	case "floyd-steinberg":
		return voxel.FloydSteinberg(ctx, cells, pal, model, cut(neighbors), tracker)
	case "riemersma":
		nb := cut(neighbors)
		bias := opts.RiemersmaInputBias
		if regionDither {
			return voxel.DitherPerComponent(ctx, cells, pal, model, nb, tracker,
				func(ctx context.Context, c []voxel.ActiveCell, p [][3]uint8, m *voxel.DitherModel, nb [][]voxel.Neighbor, tr progress.Tracker) ([]int32, error) {
					return voxel.Riemersma(ctx, c, p, m, nb, bias, tr)
				})
		}
		return voxel.Riemersma(ctx, cells, pal, model, nb, bias, tracker)
	case "bn-adapt-5":
		// Adaptive simplex blue-noise threshold dither: per-cell
		// best-K simplex (1..palette_size) selected by per-cell
		// projection-error tolerance, with LDS-driven choice
		// among simplex vertices. Trades a small drift for big
		// reductions in wander on uniform/near-flat regions
		// (where Riemersma's window accumulator forces visible
		// far-palette picks). The tolerance is pinned to 5 by the
		// mode name (opts.BlueNoiseTolerance is NOT consulted) so
		// the product and the election ballots score the same
		// algorithm.
		return voxel.BlueNoiseAdaptive(ctx, cells, pal, model, cut(neighbors), 5, tracker)
	default:
		return voxel.AssignColors(ctx, cells, pal)
	}
}

// runDither is StageDither's body (see stageDefs).
func (r *pipelineRun) runDither() (any, error) {
	po, err := r.Palette()
	if err != nil {
		return nil, err
	}
	vo, err := r.Voxelize()
	if err != nil {
		return nil, err
	}
	// Budget: dither work units + flood-fill work units. Most modes
	// do one dither pass over n cells, so dither = n. dlc-d30-p7 runs
	// dlcCorrectionPasses passes back-to-back, so its dither budget
	// scales accordingly. The internal passes use a tracker wrapper
	// that offsets per-pass progress onto a single continuous bar --
	// see ditherPassTracker.
	ditherMode := r.opts.Dither
	ditherUnits := len(po.Cells)
	if ditherMode == "dlc-d30-p7" {
		ditherUnits = dlcCorrectionPasses * len(po.Cells)
	}
	stage := progress.BeginStage(r.tracker, stageNames[StageDither], true, ditherUnits+len(po.Cells))
	defer stage.Done()
	cells := po.Cells
	pal := po.Palette
	// The dither scores each palette candidate by its PREDICTED PRINTED
	// appearance under the transmittance model (voxel.DitherModel): a candidate
	// c presents eff(c, target) = C_c + β_c·T_c∘(target − C_c), the dither picks
	// the nearest eff and diffuses target − eff(chosen). This supersedes the old
	// opacity-mass diffusion; opaque filaments (β = 0) fall back to the classic
	// nearest-color dither, bit-for-bit. HonorTD (default on) gates it — off, the
	// model is opaque and every mode is the plain area-weighted dither.
	//
	// The "layered" model (opt-in, now vestigial) instead pre-transforms the
	// palette into effective infill-aware colors and dithers against those with
	// the classic (opaque) decision; see voxel.EffectivePalette. Either way
	// assignments are palette indices, so counting/export keep using po.Palette.
	var model *voxel.DitherModel
	layeredTD := r.opts.HonorTD && r.opts.TDModel == "layered"
	if layeredTD {
		plog.Printf("  Layered TD: shell thickness %.3f mm (derived from printer process profile)",
			r.opts.ShellThicknessMM)
		pal = voxel.EffectivePalette(po.Palette, po.PaletteTDs, r.opts.LayerHeight, r.opts.ShellThicknessMM, po.Palette[0])
		model = voxel.NewDitherModel(pal, nil, 0, 0, false)
	} else {
		ell, kappa := simNeighborParams(r.opts.LayerHeight)
		model = voxel.NewDitherModel(po.Palette, po.PaletteTDs, float64(ell), kappa, r.opts.HonorTD)
	}
	tDither := time.Now()
	var assignments []int32
	var derr error
	// Phase 2 transition: cellslicer Voxelize doesn't yet
	// populate the adjacency graph (Phase 3 will). Error-
	// diffusion dithers degenerate to nearest-palette without
	// neighbors, so short-circuit to AssignColors when the
	// graph is empty, regardless of requested mode.
	if len(vo.Neighbors) == 0 {
		assignments, derr = voxel.AssignColors(r.ctx, cells, pal)
		if derr != nil {
			return nil, derr
		}
		plog.Printf("  Dithered (none; cell-adjacency graph empty, Phase 3 TODO) %d cells in %.1fs",
			len(cells), time.Since(tDither).Seconds())
		return &ditherOutput{Assignments: assignments}, nil
	}
	assignments, derr = ditherAssignments(r.ctx, r.opts, cells, pal, model, vo.Neighbors, r.tracker)
	if derr != nil {
		return nil, derr
	}
	plog.Printf("  Dithered (%s) %d cells in %.1fs", ditherMode, len(cells), time.Since(tDither).Seconds())
	counts := make([]int, len(pal))
	for _, a := range assignments {
		counts[a]++
	}
	total := len(assignments)
	order := make([]int, len(pal))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return counts[order[a]] > counts[order[b]] })
	for _, i := range order {
		// Log the nominal filament color (the assignment is a palette-slot
		// index); pal may hold layered-model effective colors here.
		c := po.Palette[i]
		plog.Printf("    #%02X%02X%02X: %d cells (%.1f%%)", c[0], c[1], c[2], counts[i], 100*float64(counts[i])/float64(total))
	}
	// The minislicer pipeline doesn't need flood-fill patches:
	// each section is its own colored region in the prism wall,
	// and Mesh3D extrudes per-section walls directly from
	// `assignments`. Leaving PatchMap/NumPatches/PatchAssignment
	// nil keeps the cached struct shape stable.
	return &ditherOutput{
		Assignments: assignments,
	}, nil
}

// Clip cuts the geometry mesh into per-cell fragments via
// cellslicer.ClipMeshToCellsManifold (Manifold per-slab boolean
// intersect; see clip_manifold.go). Each output face is tagged with
// the dithered palette index of its source cell; faces from cells
// with no dither assignment fall back to the mesh's most-common
// palette index. The geometry mesh must be closed and orientable —
// the mesh-repair paths (fwn / alpha-wrap) produce this directly; for
// raw meshes the pipeline relies on opts.RepairEnabled().
// cutFaceSeamBandCells is the width, in cell hops, of the dithered rim
// kept around a VISIBLE cut face's perimeter (the part of the join you
// see when the halves are reassembled). Cells deeper than this — and all
// hidden cut-face cells — are flat-filled with one filament. Fixed: the
// flat cut-face fill is always on for splits; this is a robustness margin,
// not a user preference. See runClip's cut-face flat fill.
const cutFaceSeamBandCells = 2

// runClip is StageClip's body (see stageDefs).
func (r *pipelineRun) runClip() (any, error) {
	do, err := r.Dither()
	if err != nil {
		return nil, err
	}
	vo, err := r.Voxelize()
	if err != nil {
		return nil, err
	}
	lo, err := r.Load()
	if err != nil {
		return nil, err
	}
	// Split, when enabled, makes the clip run once per half against
	// that half's bed-space geometry. See docs/split-cellslicer.md.
	so, err := r.Split()
	if err != nil {
		return nil, err
	}

	// Instant approximate preview: a colored "splat cloud" of one small quad
	// per visible cell, using the dither assignments that already exist before
	// this (slow, cold) clip runs. Because stage bodies execute only on a
	// cache miss, this fires exactly when the user is about to wait minutes for
	// Clip + Merge — so they see the dithered colors within seconds instead.
	// Skip the build entirely when headless (CLI / tests): no preview sink.
	if r.onOutputPreview != nil {
		var normalXform func(halfIdx byte, normal [3]float32) [3]float32
		if so.Enabled {
			// Centroids are already in bed coords, but CellSample.Normal is in
			// the color-model frame. Rotate the direction into bed coords via
			// the half's forward rigid transform: Apply is affine, so
			// Apply(n) - Apply(0) is exactly the rotation applied to n.
			spl := so
			normalXform = func(halfIdx byte, n [3]float32) [3]float32 {
				if int(halfIdx) >= len(spl.Xform) {
					return n
				}
				t := spl.Xform[int(halfIdx)]
				o := t.Apply([3]float32{0, 0, 0})
				p := t.Apply(n)
				return [3]float32{p[0] - o[0], p[1] - o[1], p[2] - o[2]}
			}
		}
		po, perr := r.Palette()
		if perr != nil {
			return nil, perr
		}
		splat := buildCellSplatPreview(vo, do.Assignments, po.Palette, normalXform)
		r.previewOutputGeometry(splat, lo.PreviewScale)
	}

	// The clip job count (cells, or merged groups) is only known
	// mid-stage, so the bar is normalized to ScaleTotal. Each
	// half/window gives its first ~15% to the sequential per-slab
	// source pre-split and the rest to the clip jobs.
	stage := progress.BeginStage(r.tracker, stageNames[StageClip], true, progress.ScaleTotal)
	defer stage.Done()
	clipProgFor := func(lo, hi int) *cellslicer.ClipProgress {
		mid := lo + (hi-lo)*15/100
		return &cellslicer.ClipProgress{
			SlabSplit: stage.Span(lo, mid),
			Jobs:      stage.Span(mid, hi),
		}
	}
	tClip := time.Now()

	// Build a global-cell-index → palette-assignment lookup.
	// Visible cells have a valid Dither output; hidden cells
	// (currently none, since SampleCells marks every textured
	// surface alpha=true) get -1.
	nGlobal := len(vo.CellSamples)
	cellAssign := make([]int32, nGlobal)
	for i := range cellAssign {
		cellAssign[i] = -1
	}
	for vi, gi := range vo.VisibleToCell {
		cellAssign[gi] = do.Assignments[vi]
	}

	// Cut-face flat fill (Split, always on). The cut exposes an interior
	// surface whose cells are mostly hidden (Alpha == false) — they were
	// dropped before dither and would be coloured by the most-common
	// fallback, or by interior-sampled colour, producing a noisy
	// multi-colour join. Paint those hidden cut-face cells (plus any deep
	// VISIBLE ones, beyond the seam band) with one exact filament so the
	// hidden join prints fast; the thin visible rim at the reassembled
	// seam keeps its dithered colour. See voxelizeOutput.CutFace.
	if so.Enabled && len(vo.CutFace) == nGlobal {
		po, perr := r.Palette()
		if perr != nil {
			return nil, perr
		}
		pal := po.Palette
		// One flat filament = nearest palette entry to the area-weighted
		// average sampled colour over all cut-face cells.
		var rs, gs, bs, ws float64
		for gi := 0; gi < nGlobal; gi++ {
			if !vo.CutFace[gi] {
				continue
			}
			s := vo.CellSamples[gi]
			w := float64(s.Area)
			if w <= 0 {
				w = 1
			}
			rs += float64(s.Color[0]) * w
			gs += float64(s.Color[1]) * w
			bs += float64(s.Color[2]) * w
			ws += w
		}
		if ws > 0 && len(pal) > 0 {
			avg := [3]uint8{uint8(rs/ws + 0.5), uint8(gs/ws + 0.5), uint8(bs/ws + 0.5)}
			flatIdx := palette.AssignPalette([][3]uint8{avg}, pal)[0]
			// Rim erosion on the VISIBLE cut-face cells: keep cells within
			// CutFaceRimCells hops of the silhouette dithered, flatten the
			// deeper visible interior. For a typical cut the visible part
			// is a one-cell perimeter ring, so nothing is eroded and the
			// whole rim stays dithered.
			globalToVisible := make([]int, nGlobal)
			for i := range globalToVisible {
				globalToVisible[i] = -1
			}
			for vi, gi := range vo.VisibleToCell {
				globalToVisible[gi] = vi
			}
			var visInterior []bool
			if len(vo.Cells) > 0 {
				visCut := make([]bool, len(vo.Cells))
				for vi, gi := range vo.VisibleToCell {
					visCut[vi] = vo.CutFace[gi]
				}
				visInterior = voxel.ClassifyCutFaceInterior(vo.Neighbors, visCut, cutFaceSeamBandCells)
			}
			nHidden, nDeepVis := 0, 0
			for gi := 0; gi < nGlobal; gi++ {
				if !vo.CutFace[gi] {
					continue
				}
				vi := globalToVisible[gi]
				if vi < 0 {
					cellAssign[gi] = flatIdx // hidden cut-face cell → flat
					nHidden++
				} else if vi < len(visInterior) && visInterior[vi] {
					cellAssign[gi] = flatIdx // deep visible cut-face cell → flat
					nDeepVis++
				}
			}
			plog.Printf("  Cut-face flat fill: filament #%02X%02X%02X on %d hidden + %d deep-visible cut cells (visible rim dithered, band %d cells)",
				pal[flatIdx][0], pal[flatIdx][1], pal[flatIdx][2], nHidden, nDeepVis, cutFaceSeamBandCells)
		}
	}

	// Cell merging groups same-kind, same-color cells within each
	// slab and clips the model against each group's merged prism in
	// one Manifold intersection (instead of one per cell), cutting
	// boolean count and removing internal seams between same-color
	// cells. Colors come from Dither, so this is purely a clip-time
	// /geometry optimisation with no effect on the dithered output.
	//
	// It is forced off under ShowSampledColors: that diagnostic colours
	// each output face by its source cell's SAMPLED input colour
	// (overrideFaceColorsFromSamples via ShellSectionIdx), which
	// needs per-cell face provenance. Merging same-palette cells
	// intentionally coarsens that provenance — fine for the real
	// palette-coloured output (a merge group shares one palette
	// index), but it would smear the per-cell sampled view. So the
	// diagnostic runs the per-cell clip to keep its provenance exact.
	// Merging is ON by default (clip-time / triangle-count win); NoCellMerge
	// opts out per-cell. Shared with the Clip cache key via
	// effectiveMergeCells so the two can never diverge.
	mergeCells := effectiveMergeCells(r.opts)
	if mergeCells {
		plog.Printf("  Clip: Manifold merged-cell intersect (same-color cells per slab, open-edge bloat=%.3gmm)",
			cellslicer.OpenEdgeBloatMM)
	} else {
		plog.Printf("  Clip: Manifold per-cell intersect (open-edge bloat=%.3gmm)",
			cellslicer.OpenEdgeBloatMM)
	}
	var (
		clipped      cellslicer.ClipResult
		shellHalfIdx []byte
		cerr         error
	)
	if so.Enabled {
		// One clip per half, against that half's bed-space geometry.
		// clipPerHalf concatenates the two results (half 0 first,
		// unified vertex table) and tags each face with its half;
		// FaceCellIdx is remapped to the global flattened-CellSlabs
		// index space so the per-cell bookkeeping below is unchanged.
		// Each half's progress window is proportional to its share
		// of the cells.
		mkHalfProg := func(cellOffset, nSub, total int) *cellslicer.ClipProgress {
			if total <= 0 {
				return nil
			}
			return clipProgFor(progress.ScaleTotal*cellOffset/total,
				progress.ScaleTotal*(cellOffset+nSub)/total)
		}
		if mergeCells {
			clipped, shellHalfIdx, cerr = clipPerHalfMerged(r.ctx, so, vo.CellSlabs, cellAssign, mkHalfProg)
		} else {
			clipped, shellHalfIdx, cerr = clipPerHalf(r.ctx, so, vo.CellSlabs, mkHalfProg)
		}
	} else {
		prog := clipProgFor(0, progress.ScaleTotal)
		if mergeCells {
			clipped, cerr = cellslicer.ClipMeshToMergedCellsManifoldProgress(r.ctx, lo.Model, vo.CellSlabs, cellAssign, prog)
		} else {
			clipped, cerr = cellslicer.ClipMeshToCellsManifoldProgress(r.ctx, lo.Model, vo.CellSlabs, prog)
		}
	}
	if cerr != nil {
		return nil, fmt.Errorf("cellslicer clip: %w", cerr)
	}
	if clipped.CellRep != nil {
		plog.Printf("  Clip merged %d cells → %d groups", len(clipped.CellRep), distinctReps(clipped.CellRep))
	}
	// Map per-face cell index → palette assignment. Faces from
	// cells with no assignment (-1) get -1, downstream
	// SafeAssignments will substitute the fallback.
	faceAssign := make([]int32, len(clipped.Faces))
	for i, gi := range clipped.FaceCellIdx {
		if gi >= 0 && int(gi) < len(cellAssign) {
			faceAssign[i] = cellAssign[gi]
		} else {
			faceAssign[i] = -1
		}
	}
	fallback := mostCommonNonNeg(faceAssign)
	for i, a := range faceAssign {
		if a < 0 {
			faceAssign[i] = fallback
		}
	}

	plog.Printf("  Clip: %d verts, %d faces in %.1fs",
		len(clipped.Verts), len(clipped.Faces), time.Since(tClip).Seconds())
	reportHolesIfEnabled("clip output", clipped.Faces)
	reportFlipsIfEnabled(clipped, shellHalfIdx, lo, so)
	if debugFlips {
		var srcModels []*loader.LoadedModel
		if so.Enabled {
			srcModels = so.Halves[:]
		} else {
			srcModels = []*loader.LoadedModel{lo.Model}
		}
		r.debugSourceMesh = assembleSourceMeshData(srcModels)
	}

	// Per-cell face-count cross-tab against partition pixel
	// bucket. Identifies the "missing geometry" suspects:
	// small cells whose outline is too thin for any source-tri
	// fragment to land inside, producing 0 faces in the clip
	// output. A high zero-face fraction in the 1-px / 2-4 px
	// buckets means surface area visible in the input mesh is
	// silently dropped at clip time.
	facesPerCell := make([]int, nGlobal)
	for _, gi := range clipped.FaceCellIdx {
		if gi >= 0 && int(gi) < nGlobal {
			facesPerCell[gi]++
		}
	}
	// Under cell merging, faces are tagged with their group's
	// representative cell, so a non-representative member's own
	// slot is 0 even though its surface was clipped (as part of the
	// group). repOf maps each cell to the representative whose face
	// count reflects the whole group, keeping "zero-face" honest.
	repOf := func(gi int) int {
		if clipped.CellRep != nil && gi < len(clipped.CellRep) {
			return int(clipped.CellRep[gi])
		}
		return gi
	}
	bucketOf := func(px int) int {
		switch {
		case px <= 1:
			return 0
		case px <= 4:
			return 1
		case px <= 16:
			return 2
		case px <= 64:
			return 3
		default:
			return 4
		}
	}
	// [kind][bucket]: [0]=ring [1]=hex
	var totalByBucket, zeroByBucket [2][5]int
	// Per-slab counters: ring/hex × total/zero-face.
	type slabStat struct {
		ringTotal, ringZero int
		hexTotal, hexZero   int
	}
	perSlab := make([]slabStat, len(vo.CellSlabs))
	gi := 0
	for si := range vo.CellSlabs {
		for ci := range vo.CellSlabs[si].Cells {
			c := &vo.CellSlabs[si].Cells[ci]
			k := 0
			if c.Kind == cellslicer.KindHex {
				k = 1
			}
			b := bucketOf(c.Pixels)
			totalByBucket[k][b]++
			zero := facesPerCell[repOf(gi)] == 0
			if zero {
				zeroByBucket[k][b]++
			}
			if k == 0 {
				perSlab[si].ringTotal++
				if zero {
					perSlab[si].ringZero++
				}
			} else {
				perSlab[si].hexTotal++
				if zero {
					perSlab[si].hexZero++
				}
			}
			gi++
		}
	}
	plog.Printf("  Clip cell→face ring: 1px=%d/%d 2-4=%d/%d 5-16=%d/%d 17-64=%d/%d 65+=%d/%d (zero-face/total)",
		zeroByBucket[0][0], totalByBucket[0][0],
		zeroByBucket[0][1], totalByBucket[0][1],
		zeroByBucket[0][2], totalByBucket[0][2],
		zeroByBucket[0][3], totalByBucket[0][3],
		zeroByBucket[0][4], totalByBucket[0][4])
	plog.Printf("  Clip cell→face hex:  1px=%d/%d 2-4=%d/%d 5-16=%d/%d 17-64=%d/%d 65+=%d/%d (zero-face/total)",
		zeroByBucket[1][0], totalByBucket[1][0],
		zeroByBucket[1][1], totalByBucket[1][1],
		zeroByBucket[1][2], totalByBucket[1][2],
		zeroByBucket[1][3], totalByBucket[1][3],
		zeroByBucket[1][4], totalByBucket[1][4])
	// Top 10 slabs by zero-face cell count. Includes Z range so
	// we can correlate with what's at that height in the input
	// (caps vs walls, horizontal trim features, etc.).
	type slabIdxStat struct {
		si    int
		total int
		zero  int
		ring  int // zero-face ring count
		hex   int // zero-face hex count
	}
	ranked := make([]slabIdxStat, 0, len(perSlab))
	for si, s := range perSlab {
		z := s.ringZero + s.hexZero
		if z == 0 {
			continue
		}
		ranked = append(ranked, slabIdxStat{si: si, total: s.ringTotal + s.hexTotal, zero: z, ring: s.ringZero, hex: s.hexZero})
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].zero > ranked[j].zero })
	topN := len(ranked)
	if topN > 10 {
		topN = 10
	}
	for k := 0; k < topN; k++ {
		entry := ranked[k]
		s := &vo.CellSlabs[entry.si]
		plog.Printf("    zero-face slab %d Z=[%.2f..%.2f]mm: %d/%d cells (ring=%d hex=%d)",
			entry.si, s.ZBot, s.ZTop, entry.zero, entry.total, entry.ring, entry.hex)
	}

	return &clipOutput{
		ShellVerts:       clipped.Verts,
		ShellFaces:       clipped.Faces,
		ShellAssignments: faceAssign,
		ShellSectionIdx:  clipped.FaceCellIdx,
		ShellHalfIdx:     shellHalfIdx,
	}, nil
}

// clipPerHalf clips each split half's bed-space geometry against its own
// slabs and concatenates (the per-cell clip path). See clipPerHalfWith
// for the shared stitching; this just supplies the per-half clip call.
// mkProg (may be nil) builds a half's progress reporter from its global
// cell range — see the Clip stage caller.
func clipPerHalf(ctx context.Context, so *splitOutput, slabs []cellslicer.Slab, mkProg func(cellOffset, nSub, total int) *cellslicer.ClipProgress) (cellslicer.ClipResult, []byte, error) {
	return clipPerHalfWith(slabs, mkProg, func(h byte, sub []cellslicer.Slab, cellOffset, nSub int, prog *cellslicer.ClipProgress) (cellslicer.ClipResult, error) {
		return cellslicer.ClipMeshToCellsManifoldProgress(ctx, so.Halves[h], sub, prog)
	})
}

// clipPerHalfMerged is the merged-cell counterpart of clipPerHalf,
// clipping connected same-color cells together per slab. cellColor is
// the global per-cell color array (cellAssign), sliced per half by cell
// offset; the resulting CellRep is offset to the global space by
// clipPerHalfWith.
func clipPerHalfMerged(ctx context.Context, so *splitOutput, slabs []cellslicer.Slab, cellColor []int32, mkProg func(cellOffset, nSub, total int) *cellslicer.ClipProgress) (cellslicer.ClipResult, []byte, error) {
	return clipPerHalfWith(slabs, mkProg, func(h byte, sub []cellslicer.Slab, cellOffset, nSub int, prog *cellslicer.ClipProgress) (cellslicer.ClipResult, error) {
		return cellslicer.ClipMeshToMergedCellsManifoldProgress(ctx, so.Halves[h], sub, cellColor[cellOffset:cellOffset+nSub], prog)
	})
}

// clipPerHalfWith clips each split half's bed-space geometry and
// concatenates into one ClipResult — half 0 faces first, a unified
// vertex table (each half's vertex indices offset) — plus a per-face
// HalfIdx array parallel to the faces. It walks slabs in CellSlabs
// order, grouping each contiguous run of one HalfIdx, and calls clipHalf
// for that run with its global cell offset and cell count.
//
// Each half's returned FaceCellIdx is half-local; clipPerHalfWith remaps
// it to the global flattened-CellSlabs index space (the same space
// cellAssign / facesPerCell use) by adding the running cell offset. If a
// half returns a CellRep (the merged clip does), it is merged into a
// global-length CellRep, offsetting both the cell index and the
// representative value it stores. See docs/split-cellslicer.md.
//
// mkProg (may be nil) builds each half's progress reporter from its
// (cellOffset, nSub, totalCells) range; the result is handed to
// clipHalf, which may receive nil.
func clipPerHalfWith(slabs []cellslicer.Slab, mkProg func(cellOffset, nSub, total int) *cellslicer.ClipProgress, clipHalf func(h byte, sub []cellslicer.Slab, cellOffset, nSub int, prog *cellslicer.ClipProgress) (cellslicer.ClipResult, error)) (cellslicer.ClipResult, []byte, error) {
	totalCells := 0
	for i := range slabs {
		totalCells += len(slabs[i].Cells)
	}
	var (
		out     cellslicer.ClipResult
		halfIdx []byte
	)
	cellOffset := 0
	start := 0
	for start < len(slabs) {
		h := slabs[start].HalfIdx
		end := start
		for end < len(slabs) && slabs[end].HalfIdx == h {
			end++
		}
		sub := slabs[start:end]
		nSub := 0
		for i := range sub {
			nSub += len(sub[i].Cells)
		}
		var prog *cellslicer.ClipProgress
		if mkProg != nil {
			prog = mkProg(cellOffset, nSub, totalCells)
		}
		cr, err := clipHalf(h, sub, cellOffset, nSub, prog)
		if err != nil {
			return cellslicer.ClipResult{}, nil, fmt.Errorf("half %d: %w", h, err)
		}
		base := uint32(len(out.Verts))
		out.Verts = append(out.Verts, cr.Verts...)
		for _, f := range cr.Faces {
			out.Faces = append(out.Faces, [3]uint32{f[0] + base, f[1] + base, f[2] + base})
		}
		for _, gi := range cr.FaceCellIdx {
			out.FaceCellIdx = append(out.FaceCellIdx, gi+int32(cellOffset))
		}
		for range cr.Faces {
			halfIdx = append(halfIdx, h)
		}
		if cr.CellRep != nil {
			if out.CellRep == nil {
				out.CellRep = make([]int32, totalCells)
			}
			for i, rep := range cr.CellRep {
				out.CellRep[cellOffset+i] = rep + int32(cellOffset)
			}
		}
		cellOffset += nSub
		start = end
	}
	return out, halfIdx, nil
}

// distinctReps counts the distinct representative indices in a CellRep
// array — i.e. the number of merge groups the cells collapsed into.
func distinctReps(cellRep []int32) int {
	seen := make(map[int32]struct{}, len(cellRep))
	for _, r := range cellRep {
		seen[r] = struct{}{}
	}
	return len(seen)
}

// mostCommonNonNeg returns the most frequent non-negative palette
// index in a, or 0 if the slice has no non-negative entries.
func mostCommonNonNeg(a []int32) int32 {
	counts := map[int32]int{}
	for _, v := range a {
		if v >= 0 {
			counts[v]++
		}
	}
	var best int32
	bestN := -1
	for k, n := range counts {
		if n > bestN {
			best = k
			bestN = n
		}
	}
	return best
}

// runMerge is StageMerge's body (see stageDefs).
func (r *pipelineRun) runMerge() (any, error) {
	co, err := r.Clip()
	if err != nil {
		return nil, err
	}
	shellVerts := co.ShellVerts
	shellFaces := co.ShellFaces
	shellAssignments := co.ShellAssignments
	shellHalfIdx := co.ShellHalfIdx
	shellSectionIdx := co.ShellSectionIdx
	if !r.opts.NoMerge {
		tMerge := time.Now()
		before := len(shellFaces)
		var merr error
		// preMergeSectionIdx is the clip's per-face cell index, parallel to
		// the pre-merge faces. Merge re-triangulates coplanar same-color
		// groups, so we carry provenance forward by remapping through the
		// per-output-face source index the merge returns (srcFace). Nil when
		// the clip carried no provenance (e.g. a stale cache).
		preMergeSectionIdx := shellSectionIdx
		if shellHalfIdx != nil {
			// Per-half merge: halves don't share vertices (clipPerHalf
			// offsets each half's vertex indices), so
			// MergeCoplanarTriangles run on the full mesh would not
			// merge across halves anyway, but the per-face HalfIdx
			// parallel array needs to track the merged face count.
			// Simplest: extract per-half slices, merge each, then
			// concatenate. Faces in clipPerHalf's output are already
			// grouped by half (h=0 then h=1), so the slice ranges
			// are contiguous.
			shellVerts, shellFaces, shellAssignments, shellHalfIdx, shellSectionIdx, merr =
				mergeSplitFaces(r.ctx, shellVerts, shellFaces, shellAssignments, shellHalfIdx, preMergeSectionIdx, r.tracker)
		} else {
			var srcFace []int32
			shellVerts, shellFaces, shellAssignments, srcFace, merr = voxel.MergeCoplanarTrianglesProvenance(r.ctx, shellVerts, shellFaces, shellAssignments, r.tracker)
			shellSectionIdx = remapSectionIdx(preMergeSectionIdx, srcFace)
		}
		if merr != nil {
			return nil, fmt.Errorf("merge: %w", merr)
		}
		plog.Printf("  Merged shell: %d -> %d faces in %.1fs", before, len(shellFaces), time.Since(tMerge).Seconds())
	} else {
		progress.BeginStage(r.tracker, stageNames[StageMerge], false, 0).Done()
	}
	plog.Printf("  Output mesh: %s", voxel.CheckWatertight(shellFaces))
	return &mergeOutput{
		ShellVerts:       shellVerts,
		ShellFaces:       shellFaces,
		ShellAssignments: shellAssignments,
		ShellSectionIdx:  shellSectionIdx,
		ShellHalfIdx:     shellHalfIdx,
	}, nil
}

// mergeSplitFaces runs MergeCoplanarTriangles independently on each
// half's contiguous face slice (clipPerHalf groups faces by half), then
// concatenates results and rebuilds the per-face HalfIdx array. Faces
// never reference across halves, so per-half merge is correct.
//
// MergeCoplanarTriangles welds each half to its own compact vertex set
// (representatives chosen among that half's own faces, so the two halves
// never share an index even where positions coincide). We concatenate the
// two welded vertex tables and offset half 1's face indices past half 0.
// sectionIdx (may be nil) is the pre-merge per-face cell index; when non-nil
// mergeSplitFaces returns the merged mesh's per-face cell index, remapped
// through each half's merge provenance and concatenated in half order. Nil in,
// nil out.
func mergeSplitFaces(
	ctx context.Context,
	verts [][3]float32,
	faces [][3]uint32,
	assignments []int32,
	halfIdx []byte,
	sectionIdx []int32,
	tracker progress.Tracker,
) ([][3]float32, [][3]uint32, []int32, []byte, []int32, error) {
	// Find the boundary between half 0 and half 1.
	boundary := len(faces)
	for i, h := range halfIdx {
		if h == 1 {
			boundary = i
			break
		}
	}
	h0Faces := faces[:boundary]
	h1Faces := faces[boundary:]
	h0Assign := assignments[:boundary]
	h1Assign := assignments[boundary:]
	var h0Sect, h1Sect []int32
	if sectionIdx != nil {
		h0Sect = sectionIdx[:boundary]
		h1Sect = sectionIdx[boundary:]
	}

	mergedH0Verts, mergedH0Faces, mergedH0Assign, h0Src, err := voxel.MergeCoplanarTrianglesProvenance(ctx, verts, h0Faces, h0Assign, tracker)
	if err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("merge half 0: %w", err)
	}
	mergedH1Verts, mergedH1Faces, mergedH1Assign, h1Src, err := voxel.MergeCoplanarTrianglesProvenance(ctx, verts, h1Faces, h1Assign, tracker)
	if err != nil {
		return nil, nil, nil, nil, nil, fmt.Errorf("merge half 1: %w", err)
	}

	combinedVerts := make([][3]float32, 0, len(mergedH0Verts)+len(mergedH1Verts))
	combinedVerts = append(combinedVerts, mergedH0Verts...)
	combinedVerts = append(combinedVerts, mergedH1Verts...)
	off := uint32(len(mergedH0Verts))
	combinedFaces := make([][3]uint32, 0, len(mergedH0Faces)+len(mergedH1Faces))
	combinedFaces = append(combinedFaces, mergedH0Faces...)
	for _, f := range mergedH1Faces {
		combinedFaces = append(combinedFaces, [3]uint32{f[0] + off, f[1] + off, f[2] + off})
	}
	combinedAssign := make([]int32, 0, len(mergedH0Assign)+len(mergedH1Assign))
	combinedAssign = append(combinedAssign, mergedH0Assign...)
	combinedAssign = append(combinedAssign, mergedH1Assign...)
	combinedHalfIdx := make([]byte, 0, len(combinedFaces))
	for range mergedH0Faces {
		combinedHalfIdx = append(combinedHalfIdx, 0)
	}
	for range mergedH1Faces {
		combinedHalfIdx = append(combinedHalfIdx, 1)
	}
	var combinedSect []int32
	if sectionIdx != nil {
		combinedSect = make([]int32, 0, len(combinedFaces))
		combinedSect = append(combinedSect, remapSectionIdx(h0Sect, h0Src)...)
		combinedSect = append(combinedSect, remapSectionIdx(h1Sect, h1Src)...)
	}
	return combinedVerts, combinedFaces, combinedAssign, combinedHalfIdx, combinedSect, nil
}

// remapSectionIdx projects a pre-merge per-face cell index (sectionIdx,
// parallel to the merge's input faces) onto the merged output faces via
// srcFace, the per-output-face source index the merge returns. Returns nil
// when sectionIdx is nil (no provenance to carry), and -1 for any output face
// whose source index falls outside sectionIdx.
func remapSectionIdx(sectionIdx, srcFace []int32) []int32 {
	if sectionIdx == nil {
		return nil
	}
	out := make([]int32, len(srcFace))
	for i, s := range srcFace {
		if s >= 0 && int(s) < len(sectionIdx) {
			out[i] = sectionIdx[s]
		} else {
			out[i] = -1
		}
	}
	return out
}
