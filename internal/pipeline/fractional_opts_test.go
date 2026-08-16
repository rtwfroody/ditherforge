package pipeline

import "testing"

// TestLegacyOptionsResolveShellThickness guards the run-path / reader-path
// contract for legacy (absolute-unit) settings files. RunCached resolves
// options through resolveFractionalOptions; every post-run cache reader
// (ExportFileWithAssignments, CellDiagnosticsAt, the debug renders) resolves
// through applyFractionalOptions. Both hash the RESOLVED options into the
// stage keys, so if only one of them derives ShellThicknessMM the run writes
// its blobs under a key the reader never computes and export dies with
// "pipeline has not been run yet". The legacy short-circuit used to skip the
// derivation entirely.
func TestLegacyOptionsResolveShellThickness(t *testing.T) {
	opts := Options{
		Input:               "model.glb",
		LegacyAbsoluteUnits: true,
		HonorTD:             true,
		NumColors:           4,
		LayerHeight:         0.2,
		NozzleDiameter:      0.4,
		// Absolute mm, as a legacy settings file stores them — neither path
		// may scale these.
		Split:                    SplitSettings{Enabled: true, Offset: 12},
		BaseColorMaterialXTileMM: 10,
	}

	r := &pipelineRun{opts: opts}
	if err := r.resolveFractionalOptions(); err != nil {
		t.Fatalf("resolveFractionalOptions: %v", err)
	}
	runOpts := r.opts
	// The extent is irrelevant on the legacy path (no fraction to convert);
	// pass a real one so a leaked conversion would show up as a mismatch.
	readerOpts := applyFractionalOptions(opts, 100)

	if runOpts.ShellThicknessMM == 0 {
		t.Fatal("run path left ShellThicknessMM at 0 for a legacy HonorTD run; " +
			"the palette stage key would not match the reader's")
	}
	if runOpts.ShellThicknessMM != readerOpts.ShellThicknessMM {
		t.Errorf("ShellThicknessMM: run path %v, reader path %v — the two resolutions diverged",
			runOpts.ShellThicknessMM, readerOpts.ShellThicknessMM)
	}
	if runOpts.Split.Offset != opts.Split.Offset || readerOpts.Split.Offset != opts.Split.Offset {
		t.Errorf("legacy Split.Offset was scaled: run %v, reader %v, want %v",
			runOpts.Split.Offset, readerOpts.Split.Offset, opts.Split.Offset)
	}
	if runOpts.BaseColorMaterialXTileMM != opts.BaseColorMaterialXTileMM ||
		readerOpts.BaseColorMaterialXTileMM != opts.BaseColorMaterialXTileMM {
		t.Errorf("legacy BaseColorMaterialXTileMM was scaled: run %v, reader %v, want %v",
			runOpts.BaseColorMaterialXTileMM, readerOpts.BaseColorMaterialXTileMM,
			opts.BaseColorMaterialXTileMM)
	}

	// The failure this actually manifests as: divergent stage keys.
	c := NewStageCache()
	for _, stage := range []StageID{StagePalette, StageDither} {
		if c.stageFnv(stage, runOpts) != c.stageFnv(stage, readerOpts) {
			t.Errorf("%s key differs between the run path and the reader path; "+
				"export would miss the cache the run wrote", stageNames[stage])
		}
	}
}
