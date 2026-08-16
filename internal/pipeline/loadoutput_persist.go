package pipeline

import (
	"bytes"
	"encoding/gob"

	"github.com/rtwfroody/ditherforge/internal/loader"
)

// loadOutput's two meshes alias each other when alpha-wrap is off.
// Gob serialization doesn't preserve pointer identity across struct
// fields, so a naive round-trip would emit two copies and decode them
// as two distinct pointers — a real correctness regression because the
// base-color path (cloneForBaseColorBake, pipeline.go) branches on
// whether these pointers are equal.
//
// The on-disk shape stores ColorModel always, plus a distinct copy of
// Model only when it differs from ColorModel. On decode, a nil
// ModelDistinct restores the alias.

type loadOutputOnDisk struct {
	ColorModel    *loader.LoadedModel
	ModelDistinct *loader.LoadedModel // nil = aliases ColorModel
	PreviewScale  float32
	ExtentMM      float32
	// The applied-base-color triple (appliedBaseColor,
	// appliedBaseColorMaterialX, appliedBaseColorMaterialXTileMM) is
	// intentionally not persisted: cache.set is handed the Load stage
	// body's output, and applyBaseColor bakes copy-on-write into a
	// replacement rather than into that object, so what reaches this
	// encoder is always the pristine pre-override state. Readers re-apply
	// the override themselves (see applyBaseColor), and because the
	// markers are unexported they decode as markersValid==false, which
	// forces that restore-and-rebake rather than trusting them.
}

func (lo *loadOutput) GobEncode() ([]byte, error) {
	od := loadOutputOnDisk{
		ColorModel:   lo.ColorModel,
		PreviewScale: lo.PreviewScale,
		ExtentMM:     lo.ExtentMM,
	}
	if lo.Model != lo.ColorModel {
		od.ModelDistinct = lo.Model
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(od); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (lo *loadOutput) GobDecode(data []byte) error {
	var od loadOutputOnDisk
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&od); err != nil {
		return err
	}
	lo.ColorModel = od.ColorModel
	lo.PreviewScale = od.PreviewScale
	lo.ExtentMM = od.ExtentMM
	if od.ModelDistinct != nil {
		lo.Model = od.ModelDistinct
	} else {
		lo.Model = lo.ColorModel
	}
	return nil
}
