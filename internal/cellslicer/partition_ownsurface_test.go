package cellslicer

import (
	"context"
	"math"
	"testing"
)

// TestOwnSurfaceNeverBuried guards the slabCoverRegions invariant that the
// cell cover target contains the XY projection of every piece of in-band
// surface. A middle slab with solid neighbours above and below has its
// interior classed as buried — unless the slab's own surface lies there
// (a thin air slot wholly inside the slab, e.g. a bumper top under a hood
// plate). That surface is visible and must get cells; without them the
// clip emits nothing and the export has a hole.
func TestOwnSurfaceNeverBuried(t *testing.T) {
	const cellSize float32 = 1.0
	square := []Loop{
		makeLoop([]Point2{{0, 0}, {20, 0}, {20, 20}, {0, 20}}, false),
	}
	fp := ComputeFootprint(square, square)
	// The slot's projection: a 4×6 patch well inside the silhouette (more
	// than one cell from every edge, so it is entirely inside `inner`).
	slot := ComputeFootprint([]Loop{
		makeLoop([]Point2{{8, 7}, {12, 7}, {12, 13}, {8, 13}}, false),
	}, nil)
	slotArea := footprintArea(slot)

	t.Run("own_surface_covered", func(t *testing.T) {
		innerCap, cover := slabCoverRegions(fp, fp, fp, slot, cellSize)
		if got := footprintArea(FootprintIntersect(innerCap, slot)); math.Abs(got-slotArea) > 1e-3*slotArea {
			t.Errorf("innerCap covers %.4f of the %.4f mm² own surface", got, slotArea)
		}
		if got := footprintArea(FootprintDifference(slot, cover)); got > 1e-6 {
			t.Errorf("cover target misses %.4f mm² of own surface", got)
		}
		// Only the slot is restored: the rest of the buried interior stays
		// excluded, so the cell count rises by the slot, not the slab.
		band := footprintArea(FootprintDifference(fp, OffsetFootprint(fp, -cellSize)))
		want := band + slotArea
		if got := footprintArea(cover); math.Abs(got-want) > 0.005*want {
			t.Errorf("cover target %.3f mm², want band+slot %.3f mm²", got, want)
		}
		cells, _, stats := PartitionSlabAnalytic(fp, fp, fp, slot, cellSize)
		if stats.RawHex == 0 {
			t.Errorf("no interior seeds for the own-surface slot (%d cells)", len(cells))
		}
	})

	t.Run("nil_own_surface_unchanged", func(t *testing.T) {
		innerCap, cover := slabCoverRegions(fp, fp, fp, nil, cellSize)
		if a := footprintArea(innerCap); a > 1e-6 {
			t.Errorf("buried slab innerCap %.4f mm², want empty", a)
		}
		band := footprintArea(FootprintDifference(fp, OffsetFootprint(fp, -cellSize)))
		if got := footprintArea(cover); math.Abs(got-band) > 0.005*band {
			t.Errorf("cover target %.3f mm², want wall band %.3f mm²", got, band)
		}
	})

	t.Run("not_buried_unchanged", func(t *testing.T) {
		// A top slab (no neighbour above) is already all cap; own surface
		// must not change the result.
		capA, coverA := slabCoverRegions(fp, fp, nil, slot, cellSize)
		capB, coverB := slabCoverRegions(fp, fp, nil, nil, cellSize)
		if a, b := footprintArea(capA), footprintArea(capB); math.Abs(a-b) > 1e-6 {
			t.Errorf("innerCap %.4f with own surface vs %.4f without", a, b)
		}
		if a, b := footprintArea(coverA), footprintArea(coverB); math.Abs(a-b) > 1e-6 {
			t.Errorf("cover %.4f with own surface vs %.4f without", a, b)
		}
	})
}

// TestSlabWallStripsCoverVerticalWall: a vertical wall projects to a line
// (dropped from SlabSurfaceFootprints), so SlabWallStrips must give every
// slab it spans a strip that encloses the line with halfWidth to spare on
// both sides — the margin that keeps the wall off the clip prism's side.
func TestSlabWallStripsCoverVerticalWall(t *testing.T) {
	const half, hw = 5, 0.02
	model := boxWallMesh(half, 0, 1)
	planes := SlabBoundaryPlanes(0, 1, 0.2)
	strips, err := SlabWallStrips(context.Background(), model, planes, hw)
	if err != nil {
		t.Fatalf("SlabWallStrips: %v", err)
	}
	if len(strips) != len(planes)-1 {
		t.Fatalf("got %d slabs, want %d", len(strips), len(planes)-1)
	}
	for si, fp := range strips {
		if fp == nil {
			t.Fatalf("slab %d: no wall strip", si)
		}
		// Points just inside and just outside the x=+half wall, mid-edge,
		// and a point well clear of every wall.
		for _, p := range [][2]float32{{half - hw/2, 0}, {half + hw/2, 0}, {0, -half + hw/2}} {
			if !fp.Contains(p[0], p[1]) {
				t.Errorf("slab %d: strip misses %v (within %.3f of a wall)", si, p, hw)
			}
		}
		if fp.Contains(0, 0) || fp.Contains(half-3*hw, 0) {
			t.Errorf("slab %d: strip reaches far from the walls", si)
		}
	}
}
