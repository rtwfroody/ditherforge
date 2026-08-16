package voxel

import (
	"testing"

	"github.com/rtwfroody/ditherforge/internal/palette"
)

// probeTargets are (target, neighborhood) linear-light pairs spanning the
// cases the dither's choose() sees: neighborhood equal to the target (the
// self-consistent case), and neighborhoods pulled well away from it.
var probeTargets = [][6]float32{
	{0.5, 0.5, 0.5, 0.5, 0.5, 0.5},
	{0.87, 0.79, 0.79, 1, 1, 1},
	{0.2, 0.05, 0.05, 0.9, 0.9, 0.9},
	{0.05, 0.05, 0.05, 0.6, 0.2, 0.2},
	{0.95, 0.95, 0.9, 0, 0, 0},
}

// TestDitherModelUnspecifiedTDIsOpaque is the end-to-end guard for
// palette.DefaultTD's contract: a filament whose TD was never specified must
// produce β = 0, so NewDitherModel's `beta <= 0` skip fires and the dither is
// bit-identical to the pre-TD (honorTD = false) model. Under the old default
// of 1.0 mm every such filament leaked β ≈ 0.62 instead.
func TestDitherModelUnspecifiedTDIsOpaque(t *testing.T) {
	pal := [][3]uint8{{0x00, 0x00, 0x00}, {0xFF, 0xFF, 0xFF}, {0xC8, 0x28, 0x28}}
	ell, kappa := palette.NeighborModelForLayer(0.2)

	// Both shapes of "unspecified": an explicit DefaultTD per entry, and a TD
	// slice that is simply absent (older payloads / callers).
	for _, tc := range []struct {
		name string
		tds  []float32
	}{
		{"DefaultTD", []float32{palette.DefaultTD, palette.DefaultTD, palette.DefaultTD}},
		{"missing", nil},
	} {
		m := NewDitherModel(pal, tc.tds, ell, kappa, true)
		if m.td {
			t.Errorf("%s: model reports translucency, want opaque", tc.name)
		}
		for i, g := range m.gain {
			if g != [3]float32{} {
				t.Errorf("%s: gain[%d] = %v, want zero (opaque)", tc.name, i, g)
			}
		}

		// Bit-for-bit identical to the classic model, neighborhood ignored.
		classic := NewDitherModel(pal, tc.tds, ell, kappa, false)
		for _, p := range probeTargets {
			gi, gr, gg, gb := m.choose(p[0], p[1], p[2], p[3], p[4], p[5])
			wi, wr, wg, wb := classic.choose(p[0], p[1], p[2], p[3], p[4], p[5])
			if gi != wi || gr != wr || gg != wg || gb != wb {
				t.Errorf("%s: choose%v = (%d, %v %v %v), want classic (%d, %v %v %v)",
					tc.name, p, gi, gr, gg, gb, wi, wr, wg, wb)
			}
		}
	}
}

// TestDitherModelExplicitTDLeaks is the other half of the contract: an
// explicitly stated TD is untouched by the opaque default and still drives the
// translucent decision path.
func TestDitherModelExplicitTDLeaks(t *testing.T) {
	pal := [][3]uint8{{0x00, 0x00, 0x00}, {0xFF, 0xFF, 0xFF}, {0xC8, 0x28, 0x28}}
	ell, kappa := palette.NeighborModelForLayer(0.2)
	tds := []float32{palette.DefaultTD, palette.DefaultTD, 4.3}

	m := NewDitherModel(pal, tds, ell, kappa, true)
	if !m.td {
		t.Fatal("model reports opaque, want the explicit TD to leak")
	}
	wantBeta := float32(palette.NeighborLeak(4.3, ell))
	if wantBeta <= 0 {
		t.Fatalf("NeighborLeak(4.3) = %v, want a positive leak", wantBeta)
	}
	// κ = 0 (the calibrated additive blend) → gain is β on every channel.
	if kappa == 0 && m.gain[2] != [3]float32{wantBeta, wantBeta, wantBeta} {
		t.Errorf("gain[2] = %v, want β = %v on all channels", m.gain[2], wantBeta)
	}
	for i := 0; i < 2; i++ {
		if m.gain[i] != [3]float32{} {
			t.Errorf("gain[%d] = %v, want zero (unspecified TD stays opaque)", i, m.gain[i])
		}
	}

	// The translucent entry must actually change a decision or its diffused
	// residual relative to the classic model — otherwise the leak is inert.
	classic := NewDitherModel(pal, tds, ell, kappa, false)
	differs := false
	for _, p := range probeTargets {
		gi, gr, gg, gb := m.choose(p[0], p[1], p[2], p[3], p[4], p[5])
		wi, wr, wg, wb := classic.choose(p[0], p[1], p[2], p[3], p[4], p[5])
		if gi != wi || gr != wr || gg != wg || gb != wb {
			differs = true
			break
		}
	}
	if !differs {
		t.Error("translucent model matched the classic model on every probe; the explicit TD had no effect")
	}
}
