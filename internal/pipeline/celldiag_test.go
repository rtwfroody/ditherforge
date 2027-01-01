package pipeline

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/rtwfroody/ditherforge/internal/diskcache"
)

// TestCellDiagnosticsHonorsBaseColor: the cached load blob holds the colors
// from before the base-color override, so the diagnostics have to re-apply it
// for RecomputedColor to match what the Voxelize run stored.
func TestCellDiagnosticsHonorsBaseColor(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short): runs the pipeline on a cube")
	}
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))

	c := NewStageCache()
	d, err := diskcache.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c.SetDisk(d)
	defer c.WaitForDiskWrites()

	size := float32(10)
	opts := Options{
		Input:          filepath.Join(repoRoot, "tests", "objects", "cube.stl"),
		ObjectIndex:    -1,
		NumColors:      4,
		NozzleDiameter: 0.4,
		LayerHeight:    0.2,
		Scale:          1,
		Size:           &size,
		Dither:         "none",
		BaseColor:      "#123456",
	}
	if _, err := RunCached(context.Background(), c, opts, nil); err != nil {
		t.Fatalf("RunCached: %v", err)
	}
	c.WaitForDiskWrites()

	pre := c.getPreload(opts)
	if pre == nil {
		t.Fatal("no preload output after the run")
	}
	vo := c.getVoxelize(applyFractionalOptions(opts, float64(pre.ScaledMaxExtentMM)))
	if vo == nil || len(vo.CellSamples) == 0 {
		t.Fatal("no cells after the run")
	}
	pick := vo.CellSamples[len(vo.CellSamples)/2].Centroid
	for i := range pick {
		pick[i] *= pre.PreviewScale
	}
	info, err := CellDiagnosticsAt(c, opts, pick)
	if err != nil {
		t.Fatalf("CellDiagnosticsAt: %v", err)
	}
	want := [3]uint8{0x12, 0x34, 0x56}
	if !info.Found || info.StoredColor != want || info.RecomputedColor != want {
		t.Errorf("found %v, stored %v, recomputed %v; want both %v",
			info.Found, info.StoredColor, info.RecomputedColor, want)
	}
}
