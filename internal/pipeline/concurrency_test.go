package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/rtwfroody/ditherforge/internal/diskcache"
	"github.com/rtwfroody/ditherforge/internal/progress"
)

// TestStageKeyConcurrentMemoIsolation runs stage-key derivation for two
// different inputs from many goroutines at once. It is a -race test first
// (the memoized key inputs — inputContentHash, inventoryContents, the
// MaterialX sampler and its warn dedup — used to be written with no
// mutex), but it also pins the correctness consequence: a torn memo
// update publishes a path from one file with the content digest of
// another, which keys blobs against the wrong model.
//
// The concurrency is not hypothetical: the Wails debug entry points
// (SelectCellDiagnostics, DebugCellsSlabSVG, SplitPreview) read the cache
// without the app mutex, so they derive keys on their own goroutine while
// the pipeline worker resolves stages.
func TestStageKeyConcurrentMemoIsolation(t *testing.T) {
	c := NewStageCache()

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
	inventory := func(body string) string {
		p := filepath.Join(t.TempDir(), "inventory.json")
		if err := os.WriteFile(p, []byte(body), 0644); err != nil {
			t.Fatalf("write inventory: %v", err)
		}
		return p
	}

	// Two distinct option sets, differing in every memoized key input:
	// input file contents, inventory contents, and MaterialX package.
	optsFor := func(input, inv, mx string) Options {
		return Options{
			Input:              input,
			InventoryFile:      inv,
			BaseColorMaterialX: mx,
			Scale:              1,
			NozzleDiameter:     0.4,
			LayerHeight:        0.2,
			Dither:             "none",
		}
	}
	a := optsFor(makeFakeInput(t), inventory(`{"a":1}`), writeMtlxTempFile(t, mtlx("0.1, 0.2, 0.3")))
	b := optsFor(makeFakeInput(t), inventory(`{"b":2,"more":"bytes"}`), writeMtlxTempFile(t, mtlx("0.9, 0.8, 0.7")))

	// Serial reference keys (also a sanity check that the two option sets
	// really are distinguishable).
	wantA := c.stageKey(StageMerge, a)
	wantB := c.stageKey(StageMerge, b)
	if wantA == "" || wantB == "" {
		t.Fatal("stage key empty; input files should be hashable")
	}
	if wantA == wantB {
		t.Fatal("the two option sets hash identically; the test can't detect a swapped memo")
	}

	const goroutines = 8
	const iterations = 40
	var wg sync.WaitGroup
	errs := make(chan string, goroutines*iterations)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				// Alternate so every goroutine keeps evicting the other's
				// memo entry — the window a torn update needs.
				opts, want, label := a, wantA, "A"
				if (g+i)%2 == 1 {
					opts, want, label = b, wantB, "B"
				}
				if got := c.stageKey(StageMerge, opts); got != want {
					errs <- "stage key for input " + label + " = " + got + "; want " + want
				}
				// Exercises the sampler memo and the warn-dedup field on
				// the same lock.
				if _, err := c.baseColorOverride(opts.BaseColorMaterialX, 1, 4, progress.NullTracker{}); err != nil {
					errs <- "baseColorOverride(" + label + "): " + err.Error()
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}
}

// TestLoadAfterHookLeavesEncoderSnapshotPristine covers the other half of
// the same hazard: on a cache miss the driver hands the live stage output
// to cache.set, whose encoder goroutine walks it while the After hook
// runs. afterLoad used to recolor ColorModel.FaceBaseColor in place, which
// is both a data race (this test is meant to be run with -race) and a
// nondeterministic blob — part pre-bake, part post-bake colors, depending
// on how far the encoder had got.
//
// Post-fix, applyBaseColor bakes copy-on-write, so:
//   - the caller sees the override applied,
//   - the blob holds the PRE-override colors, which is what its readers
//     (celldiag, the debug previews, the next session's warm load) assume
//     — they re-apply the override themselves, and
//   - the run's memo adopts the replacement, so a second resolve is a
//     no-op fast path rather than another copy.
func TestLoadAfterHookLeavesEncoderSnapshotPristine(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test (-short): parses and loads a mesh")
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

	override := [4]uint8{0x12, 0x34, 0x56, 255}
	opts := Options{
		Input:          filepath.Join(repoRoot, "tests", "objects", "cube.stl"),
		ObjectIndex:    -1,
		NumColors:      4,
		NozzleDiameter: 0.4,
		LayerHeight:    0.2,
		Scale:          1,
		Dither:         "none",
		BaseColor:      "#123456",
	}
	r := &pipelineRun{ctx: context.Background(), cache: c, opts: opts, tracker: progress.NullTracker{}}

	// Cold resolve: Load misses, the body's output goes to cache.set, and
	// afterLoad bakes the override on top.
	lo, err := r.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(lo.ColorModel.FaceBaseColor) == 0 {
		t.Fatal("loaded model has no FaceBaseColor; the bake would be a no-op")
	}
	for i, got := range lo.ColorModel.FaceBaseColor {
		if got != override {
			t.Fatalf("face %d base color = %v; want the baked override %v", i, got, override)
		}
	}

	// A second resolve must hand back the same object (the driver adopted
	// the copy-on-write replacement) and must not re-copy.
	again, err := r.Load()
	if err != nil {
		t.Fatalf("second Load: %v", err)
	}
	if again != lo {
		t.Error("second Load returned a different pointer; runAfter did not re-memoize the replacement")
	}

	// What the encoder actually wrote: pristine, and byte-identical to the
	// stage body's output rather than a mix.
	c.WaitForDiskWrites()
	blob := c.getLoad(opts)
	if blob == nil {
		t.Fatal("StageLoad blob missing; expected the async cache.set to have landed")
	}
	if len(blob.ColorModel.FaceBaseColor) != len(lo.ColorModel.FaceBaseColor) {
		t.Fatalf("blob has %d face colors, live output has %d",
			len(blob.ColorModel.FaceBaseColor), len(lo.ColorModel.FaceBaseColor))
	}
	for i, got := range blob.ColorModel.FaceBaseColor {
		if got == override {
			t.Fatalf("face %d of the cached blob carries the baked override %v; "+
				"the After hook mutated the object handed to cache.set", i, got)
		}
	}
}
