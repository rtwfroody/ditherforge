// Color warp using Gaussian RBF interpolation with hard cutoff in CIELAB space.
// The frontend has a real-time GLSL preview that must match this logic.
// If you change the RBF kernel, Lab conversion, or sigma scaling here,
// update the JS/GLSL mirror in frontend/src/lib/components/ModelViewer.svelte.
package voxel

import (
	"fmt"
	"math"
	"sort"

	colorful "github.com/lucasb-eyer/go-colorful"
)

// ColorWarpPin maps a source color to a target color in Lab space.
type ColorWarpPin struct {
	Source [3]uint8
	Target [3]uint8
	Sigma  float64 // falloff in standard delta-E units; 0 = auto
}

// rbfSystem holds precomputed RBF weights for color warping.
type rbfSystem struct {
	sourceLab [][3]float64 // pin source colors in Lab
	weights   [][3]float64 // solved weights per pin (L, a, b)
	sigmas    []float64    // per-pin scaled sigma (go-colorful scale)
}

// rbfKernel evaluates a Gaussian with hard cutoff at the reach radius.
// phi(r) = exp(-4.5 * r²) for r < 1, else 0, where r = dist/sigma.
// This is equivalent to a Gaussian with effective sigma = reach/3,
// hard-clipped at 3 sigma (~1% value — invisible discontinuity).
func rbfKernel(distSq, sigma float64) float64 {
	rSq := distSq / (sigma * sigma)
	if rSq >= 1 {
		return 0
	}
	return math.Exp(-4.5 * rSq)
}

// solveRBF builds the RBF interpolation system with per-pin sigmas.
// Sources, deltas, and sigmas are in go-colorful Lab scale (standard CIELAB / 100).
// Sigma acts as a hard cutoff radius: colors beyond sigma distance are unaffected.
func solveRBF(sources [][3]float64, deltas [][3]float64, sigmas []float64) (*rbfSystem, error) {
	n := len(sources)
	if n == 0 {
		return nil, fmt.Errorf("no warp pins")
	}
	if n != len(deltas) || n != len(sigmas) {
		return nil, fmt.Errorf("sources/deltas/sigmas length mismatch")
	}

	// Build the n×n Phi matrix.
	// Each basis function j uses its own sigma, so the matrix is NOT symmetric
	// when pins have different sigmas. Gaussian elimination handles it.
	phi := make([][]float64, n)
	for i := range n {
		phi[i] = make([]float64, n)
		for j := range n {
			dL := sources[i][0] - sources[j][0]
			da := sources[i][1] - sources[j][1]
			db := sources[i][2] - sources[j][2]
			distSq := dL*dL + da*da + db*db
			phi[i][j] = rbfKernel(distSq, sigmas[j])
		}
	}

	// Solve Phi * W = D for each of L, a, b channels using Gaussian elimination.
	weights := make([][3]float64, n)
	for ch := range 3 {
		rhs := make([]float64, n)
		for i := range n {
			rhs[i] = deltas[i][ch]
		}
		w, err := gaussElim(phi, rhs)
		if err != nil {
			return nil, fmt.Errorf("RBF solve channel %d: %w", ch, err)
		}
		for i := range n {
			weights[i][ch] = w[i]
		}
	}

	return &rbfSystem{
		sourceLab: sources,
		weights:   weights,
		sigmas:    sigmas,
	}, nil
}

// eval computes the warped Lab color for a given input Lab color.
func (sys *rbfSystem) eval(L, a, b float64) (float64, float64, float64) {
	var sumL, sumA, sumB float64
	for i, src := range sys.sourceLab {
		dL := L - src[0]
		dA := a - src[1]
		dB := b - src[2]
		distSq := dL*dL + dA*dA + dB*dB
		phi := rbfKernel(distSq, sys.sigmas[i])
		sumL += sys.weights[i][0] * phi
		sumA += sys.weights[i][1] * phi
		sumB += sys.weights[i][2] * phi
	}
	return L + sumL, a + sumA, b + sumB
}

// gaussElim solves Ax = b using Gaussian elimination with partial pivoting.
// The input matrix A is copied internally. Returns the solution vector.
func gaussElim(A [][]float64, b []float64) ([]float64, error) {
	n := len(b)
	// Augmented matrix [A|b].
	aug := make([][]float64, n)
	for i := range n {
		aug[i] = make([]float64, n+1)
		copy(aug[i], A[i])
		aug[i][n] = b[i]
	}

	for col := range n {
		// Partial pivoting.
		maxRow := col
		maxVal := math.Abs(aug[col][col])
		for row := col + 1; row < n; row++ {
			if v := math.Abs(aug[row][col]); v > maxVal {
				maxVal = v
				maxRow = row
			}
		}
		if maxVal < 1e-12 {
			return nil, fmt.Errorf("singular matrix at column %d", col)
		}
		aug[col], aug[maxRow] = aug[maxRow], aug[col]

		// Eliminate below.
		pivot := aug[col][col]
		for row := col + 1; row < n; row++ {
			factor := aug[row][col] / pivot
			for j := col; j <= n; j++ {
				aug[row][j] -= factor * aug[col][j]
			}
		}
	}

	// Back-substitute.
	x := make([]float64, n)
	for i := n - 1; i >= 0; i-- {
		x[i] = aug[i][n]
		for j := i + 1; j < n; j++ {
			x[i] -= aug[i][j] * x[j]
		}
		x[i] /= aug[i][i]
	}
	return x, nil
}

// autoSigma computes a default sigma from pairwise distances between source
// colors. Uses median pairwise distance, or a fixed default for a single pin.
func autoSigma(sources [][3]float64) float64 {
	if len(sources) <= 1 {
		// Single pin: use 30 standard delta-E units = 0.3 in go-colorful scale.
		return 0.3
	}
	var dists []float64
	for i := range sources {
		for j := i + 1; j < len(sources); j++ {
			dL := sources[i][0] - sources[j][0]
			da := sources[i][1] - sources[j][1]
			db := sources[i][2] - sources[j][2]
			dists = append(dists, math.Sqrt(dL*dL+da*da+db*db))
		}
	}
	sort.Float64s(dists)
	median := dists[len(dists)/2]
	if median < 0.05 {
		median = 0.05 // floor to avoid near-zero sigma
	}
	return median / 2
}

// maxDupLabDist caps how far apart two pin sources may be and still count as
// "duplicates". Pin sources are 8-bit RGB triplets, and the closest any two
// *distinct* 8-bit colors get in go-colorful Lab space is 2.02e-4 (0.02 delta-E,
// between #09FFFF and #0AFFFF). Capping below that guarantees the duplicate
// check can never reject a pin set whose sources really are different colors,
// so valid warps keep their exact numeric solution.
const maxDupLabDist = 1e-4

// duplicateSourcePins reports the first pair of pins whose source colors are
// too close to distinguish at the sigma they are evaluated with. Such rows of
// the Phi matrix are identical to within round-off, which makes the RBF system
// singular. The tolerance is relative to the tighter of the two sigmas (the
// kernel only resolves distances on the order of its own reach) and clamped by
// maxDupLabDist.
func duplicateSourcePins(sources [][3]float64, sigmas []float64) (int, int, bool) {
	for i := range sources {
		for j := i + 1; j < len(sources); j++ {
			sigma := math.Min(sigmas[i], sigmas[j])
			tol := math.Min(sigma*1e-3, maxDupLabDist)
			dL := sources[i][0] - sources[j][0]
			da := sources[i][1] - sources[j][1]
			db := sources[i][2] - sources[j][2]
			if math.Sqrt(dL*dL+da*da+db*db) < tol {
				return i, j, true
			}
		}
	}
	return 0, 0, false
}

// hexRGB formats an RGB triplet as #RRGGBB for user-facing messages.
func hexRGB(rgb [3]uint8) string {
	return fmt.Sprintf("#%02X%02X%02X", rgb[0], rgb[1], rgb[2])
}

// rgbToLab converts an RGB triplet to go-colorful Lab values.
func rgbToLab(rgb [3]uint8) (float64, float64, float64) {
	c := colorful.Color{
		R: float64(rgb[0]) / 255.0,
		G: float64(rgb[1]) / 255.0,
		B: float64(rgb[2]) / 255.0,
	}
	return c.Lab()
}

// labToRGB converts go-colorful Lab values to a clamped RGB triplet.
func labToRGB(L, a, b float64) [3]uint8 {
	c := colorful.Lab(L, a, b).Clamped()
	return [3]uint8{
		uint8(math.Round(c.R * 255)),
		uint8(math.Round(c.G * 255)),
		uint8(math.Round(c.B * 255)),
	}
}

// newRBFSystem builds the Gaussian-RBF interpolation system for a set of
// warp pins. The returned system's eval() maps any input color toward the
// pin targets, exact at the pin sources and decaying smoothly with CIELAB
// distance. Pins must be non-empty.
func newRBFSystem(pins []ColorWarpPin) (*rbfSystem, error) {
	// Convert pins to Lab.
	// go-colorful uses Lab values scaled by 1/100 relative to standard CIELAB.
	sources := make([][3]float64, len(pins))
	deltas := make([][3]float64, len(pins))
	for i, p := range pins {
		sL, sa, sb := rgbToLab(p.Source)
		tL, ta, tb := rgbToLab(p.Target)
		sources[i] = [3]float64{sL, sa, sb}
		deltas[i] = [3]float64{tL - sL, ta - sa, tb - sb}
	}

	// Build per-pin sigmas. Use auto for any pin with Sigma == 0.
	defaultSigma := autoSigma(sources)
	sigmas := make([]float64, len(pins))
	for i, p := range pins {
		if p.Sigma > 0 {
			sigmas[i] = p.Sigma / 100.0 // scale from standard delta-E to go-colorful
		} else {
			sigmas[i] = defaultSigma
		}
	}

	// Near-duplicate sources make the Phi rows identical and the solve
	// singular. Catch it here so the user gets an actionable message naming
	// the offending pins instead of a raw "singular matrix" from the solver.
	if i, j, ok := duplicateSourcePins(sources, sigmas); ok {
		return nil, fmt.Errorf("color warp: pins %d and %d have nearly identical source colors (%s vs %s); remove or adjust one",
			i+1, j+1, hexRGB(pins[i].Source), hexRGB(pins[j].Source))
	}

	sys, err := solveRBF(sources, deltas, sigmas)
	if err != nil {
		return nil, fmt.Errorf("color warp: %w; check for duplicate or near-duplicate pin source colors", err)
	}
	return sys, nil
}

// The warp is applied per-color through ColorTransform (see
// colortransform.go), built on newRBFSystem + rbfSystem.eval above. The
// former WarpCellColors batch helper was removed when color correction moved
// into the sampler.
