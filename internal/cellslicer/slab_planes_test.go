package cellslicer

import (
	"math"
	"testing"

	"github.com/rtwfroody/ditherforge/internal/manifoldbool"
)

var planeSchedules = []struct{ first, upper float32 }{
	{0.2, 0.08}, {0.25, 0.16}, {0.2, 0.2}, {0.3, 0.1333},
}

// TestSlabBoundaryPlanesClearOfVertexGrid: model vertices sit on whole
// microns, and a cut within a few nanometres of one can lose surface, so
// every plane must stay well away from whole microns (and from half
// microns, where Quantize ties). The planes must also enclose the model.
func TestSlabBoundaryPlanesClearOfVertexGrid(t *testing.T) {
	const height = 300
	for _, s := range planeSchedules {
		for _, zMin := range []float32{0, 0.123, -17.046, 0.0006, 0.0004} {
			zMax := zMin + height
			planes := SlabBoundaryPlanesFirst(zMin, zMax, s.first, s.upper)
			if planes[0] >= zMin || planes[len(planes)-1] <= zMax {
				t.Errorf("first %g upper %g zMin %g: planes [%g, %g] do not enclose [%g, %g]",
					s.first, s.upper, zMin, planes[0], planes[len(planes)-1], zMin, zMax)
			}
			for i, z := range planes {
				if i > 0 && z <= planes[i-1] {
					t.Fatalf("first %g upper %g zMin %g: plane %d not above plane %d", s.first, s.upper, zMin, i, i-1)
				}
				um := float64(z) * clipperScale
				dist := math.Abs(um - math.Round(um))
				if dist < 0.2 || dist > 0.3 {
					t.Errorf("first %g upper %g zMin %g: plane %d is %.4f µm from a whole micron, want 0.2-0.3",
						s.first, s.upper, zMin, i, dist)
					break
				}
				if i > 0 && i < len(planes)-1 {
					want := float64(zMin) + float64(s.first) + float64(i-1)*float64(s.upper)
					if d := math.Abs(float64(z)-want) * clipperScale; d > 1 {
						t.Errorf("first %g upper %g zMin %g: plane %d is %.3f µm off the print layer", s.first, s.upper, zMin, i, d)
						break
					}
				}
			}
		}
	}
}

// topArea sums the area of the upward-facing faces.
func topArea(v [][3]float32, f [][3]uint32) float64 {
	var sum float64
	for _, t := range f {
		a, b, c := v[t[0]], v[t[1]], v[t[2]]
		ux, uy, uz := float64(b[0]-a[0]), float64(b[1]-a[1]), float64(b[2]-a[2])
		vx, vy, vz := float64(c[0]-a[0]), float64(c[1]-a[1]), float64(c[2]-a[2])
		nx, ny, nz := uy*vz-uz*vy, uz*vx-ux*vz, ux*vy-uy*vx
		if mag := math.Sqrt(nx*nx + ny*ny + nz*nz); nz > 0.5*mag {
			sum += mag / 2
		}
	}
	return sum
}

// TestSlabCutsKeepNearlyFlatTops cuts a wide box at every slab plane of a
// real layer schedule. The box top is off level by 1 µm (centre against
// corners) and sits at the whole microns next to the plane, the hardest
// place for the cut. No top surface may be lost.
func TestSlabCutsKeepNearlyFlatTops(t *testing.T) {
	const height = 80
	for _, w := range []float32{10, 200} {
		for _, s := range planeSchedules {
			planes := SlabBoundaryPlanesFirst(0, height, s.first, s.upper)
			for i, z := range planes[1 : len(planes)-1] {
				um := math.Round(float64(z) * clipperScale)
				for _, d := range []float64{-1, 1} {
					hi := float32(um * invClipperScale)
					mid := float32((um + d) * invClipperScale)
					v := [][3]float32{
						{0, 0, 0}, {w, 0, 0}, {w, w, 0}, {0, w, 0},
						{0, 0, hi}, {w, 0, hi}, {w, w, hi}, {0, w, hi},
						{w / 2, w / 2, mid},
					}
					f := [][3]uint32{
						{0, 2, 1}, {0, 3, 2},
						{4, 5, 8}, {5, 6, 8}, {6, 7, 8}, {7, 4, 8},
						{0, 1, 5}, {0, 5, 4}, {2, 3, 7}, {2, 7, 6},
						{0, 4, 7}, {0, 7, 3}, {1, 2, 6}, {1, 6, 5},
					}
					m, err := manifoldbool.FromMesh(v, f)
					if err != nil {
						t.Fatalf("FromMesh: %v", err)
					}
					above, below, err := manifoldbool.SplitByPlane(m, 0, 0, 1, float64(z))
					if err != nil {
						t.Fatalf("SplitByPlane: %v", err)
					}
					av, af := above.ToMeshFiltered(m.OriginalID())
					bv, bf := below.ToMeshFiltered(m.OriginalID())
					orig := topArea(v, f)
					loss := (orig - topArea(av, af) - topArea(bv, bf)) / orig
					above.Close()
					below.Close()
					m.Close()
					if math.Abs(loss) > 2e-6 {
						t.Errorf("width %g, layers %g/%g, plane %d (z=%.6f): lost %.5f%% of the top",
							w, s.first, s.upper, i+1, z, loss*100)
					}
				}
			}
		}
	}
}
