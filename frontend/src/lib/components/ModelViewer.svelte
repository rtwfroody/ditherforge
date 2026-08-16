<script lang="ts">
  import { onDestroy, untrack } from 'svelte';
  import { Canvas, T } from '@threlte/core';
  import { OrbitControls } from '@threlte/extras';
  import Invalidator from './Invalidator.svelte';
  import AxesGizmo from './AxesGizmo.svelte';
  import ColorPicker3D from './ColorPicker3D.svelte';
  import StickerPlacer from './StickerPlacer.svelte';
  import TrianglePicker3D from './TrianglePicker3D.svelte';
  import CellPicker3D from './CellPicker3D.svelte';
  import SnapshotCapture from './SnapshotCapture.svelte';
  import { OrbitControls as OrbitControlsImpl } from 'three/examples/jsm/controls/OrbitControls.js';
  import * as THREE from 'three';
  import { LogMessage } from '../../../wailsjs/go/main/App';
  import { LoaderCircleIcon, CheckIcon } from '@lucide/svelte';
  import type { CutPlanePreview } from '$lib/types';


  function log(msg: string) {
    LogMessage('info', msg);
  }

  import { SharedCamera } from './SharedCamera.svelte';

  // View-space light directions ported from OrcaSlicer's
  // resources/shaders/110/mm_gouraud.fs. DirectionalLight is scale-invariant
  // (only the direction target-to-light matters), so the magnitude here is
  // just "big enough to read as a position."
  const LIGHT_TOP_DIR = [-0.4575, 0.4575, 0.7625] as const;
  const LIGHT_FRONT_DIR = [0.6985, 0.1397, 0.6985] as const;
  const LIGHT_POS_SCALE = 10;

  type WarpPin = { sourceHex: string; targetHex: string; sigma: number };
  type StageInfo = {
    name: string;
    status: 'running' | 'done';
    hasProgress: boolean;
    current: number;
    total: number;
    // Stage was replayed from the disk cache; label persists through 'done'.
    cached: boolean;
    startedAt: number;
    elapsed: number;
    lastBeatAt: number;
  };

  // The backend guarantees a liveness signal (progress or heartbeat)
  // at least every ~500ms per running stage. Past this silence
  // threshold the stage renders as stalled. 4× the heartbeat interval
  // tolerates event-loop jitter without false positives.
  const STALL_THRESHOLD_MS = 2000;

  function isStalled(stage: StageInfo, _tick: number): boolean {
    return stage.status === 'running' && Date.now() - stage.lastBeatAt > STALL_THRESHOLD_MS;
  }

  let {
    meshUrl,
    overlayMeshUrl,
    label,
    viewerId,
    camera: sharedCamera,
    errorMessage,
    brightness = 0,
    contrast = 0,
    saturation = 0,
    pickMode = false,
    pickTriangleMode = false,
    pickCellMode = false,
    stickerPlaceMode = false,
    stickerImage = '',
    stickerSize = 1,
    stickerRotation = 0,
    onColorPick,
    onTrianglePick,
    onCellPick,
    onStickerPlace,
    warpPins = [],
    loading = '',
    stages = [],
    stageTick = 0,
    progressActive = true,
    cutPlane = null,
    pipelineError = '',
    viewMode = 'solid',
    printSim = false,
    printSimColors = null,
    onCaptureReady,
  }: {
    meshUrl?: string;
    overlayMeshUrl?: string;
    label: string;
    viewerId: string;
    camera: SharedCamera;
    errorMessage?: string;
    brightness?: number;
    contrast?: number;
    saturation?: number;
    pickMode?: boolean;
    pickTriangleMode?: boolean;
    pickCellMode?: boolean;
    stickerPlaceMode?: boolean;
    stickerImage?: string;
    stickerSize?: number;
    stickerRotation?: number;
    onColorPick?: (hex: string) => void;
    onTrianglePick?: (hit: {
      viewerId: string;
      viewerLabel: string;
      faceIndex: number;
      vertices: [
        [number, number, number],
        [number, number, number],
        [number, number, number],
      ];
    }) => void;
    onCellPick?: (hit: {
      viewerId: string;
      viewerLabel: string;
      faceIndex: number;
      point: [number, number, number];
    }) => void;
    onStickerPlace?: (point: [number, number, number], normal: [number, number, number], cameraUp: [number, number, number]) => void;
    warpPins?: WarpPin[];
    loading?: string;
    stages?: StageInfo[];
    stageTick?: number;
    // When false (run finished), the progress overlay is hidden so the
    // completed output mesh shows unobstructed. Errors still surface via
    // pipelineError regardless.
    progressActive?: boolean;
    cutPlane?: CutPlanePreview | null;
    pipelineError?: string;
    viewMode?: 'solid' | 'hidden-line';
    // Print-translucency simulation (output viewer only). When printSim is
    // true and printSimColors is a non-empty map, each face's baked nominal
    // palette color is swapped for the TD-effective color the physical print
    // shows. The key is the packed nominal RGB (r<<16 | g<<8 | b); the value
    // is the effective [r,g,b] bytes. Toggling re-colors the cached mesh with
    // no refetch. Null/empty (or printSim=false) renders nominal colors.
    printSim?: boolean;
    printSimColors?: Map<number, [number, number, number]> | null;
    // Called with a capture function once the WebGL context is live (and null
    // when it tears down). Invoke the function to grab the current render as a
    // PNG data URL. Only wired for viewers that need snapshots (e.g. the input
    // viewer feeding the dither-mode picker previews).
    onCaptureReady?: (capture: (() => string | null) | null) => void;
  } = $props();

  // Non-solid view modes use dedicated materials rather than mutating the
  // colored scene materials in place — keeps lifecycle simple (the scene's
  // materials own their textures/uniforms and shouldn't be toggled out from
  // under their build path).
  //   Hidden-line mode: render `viewSolidMat` first (white, with polygonOffset
  //     to push it slightly back in z) to fill the depth buffer (hiding back
  //     edges) and lay down a white base, then a translucent clone of each
  //     real material on top (see `paleMaterials`) so the true colors wash
  //     toward white ("pale"), then `viewWireMat` on top.
  const viewSolidMat = new THREE.MeshBasicMaterial({
    color: 0xffffff,
    polygonOffset: true,
    polygonOffsetFactor: 1,
    polygonOffsetUnits: 1,
  });
  const viewWireMat = new THREE.MeshBasicMaterial({
    color: 0x000000,
    wireframe: true,
  });
  onDestroy(() => {
    viewSolidMat.dispose();
    viewWireMat.dispose();
  });

  // Compute live elapsed time for a running stage. The _tick parameter
  // creates a Svelte reactive dependency so this re-evaluates on each tick.
  function elapsedSince(startedAt: number, _tick: number): string {
    return ((Date.now() - startedAt) / 1000).toFixed(1);
  }

  // Color adjustment GLSL snippet. Must match Go's AdjustColor exactly.
  // Go operates on sRGB values, so we convert linear→sRGB before adjusting,
  // then sRGB→linear after, since Three.js works in linear space.
  const colorAdjustGLSL = `
    uniform float uBrightness;
    uniform float uContrast;
    uniform float uSaturation;

    float adjLinearToSRGB(float c) {
      return c <= 0.0031308 ? 12.92 * c : 1.055 * pow(c, 1.0 / 2.4) - 0.055;
    }
    float adjSRGBToLinear(float c) {
      return c <= 0.04045 ? c / 12.92 : pow((c + 0.055) / 1.055, 2.4);
    }
  `;
  const colorAdjustApply = `
    {
      // Convert to sRGB for adjustment (matching Go's AdjustColor).
      vec3 c = vec3(adjLinearToSRGB(diffuseColor.r), adjLinearToSRGB(diffuseColor.g), adjLinearToSRGB(diffuseColor.b));
      c = c + uBrightness;
      c = (c - 0.5) * uContrast + 0.5;
      float lum = dot(c, vec3(0.2126, 0.7152, 0.0722));
      c = mix(vec3(lum), c, uSaturation);
      c = clamp(c, 0.0, 1.0);
      // Convert back to linear for Three.js lighting.
      diffuseColor.rgb = vec3(adjSRGBToLinear(c.r), adjSRGBToLinear(c.g), adjSRGBToLinear(c.b));
    }
  `;

  // Shared uniforms object so all materials update together.
  const colorUniforms = {
    uBrightness: { value: 0.0 },
    uContrast: { value: 1.0 },
    uSaturation: { value: 1.0 },
  };

  // --- Color Warp Preview (full RBF in GLSL) ---
  // This is a JS/GLSL mirror of the Go backend in internal/voxel/colorwarp.go.
  // If you change the RBF kernel, Lab conversion, or sigma scaling here,
  // update the Go implementation to match (and vice versa).

  const MAX_WARP_PINS = 8;

  // Mirror of maxDupLabDist in colorwarp.go: the closest two *distinct* 8-bit
  // colors ever get in Lab space is 2.02e-4, so a tolerance below that can only
  // fire on genuinely duplicated pin sources.
  const MAX_DUP_LAB_DIST = 1e-4;

  const warpUniforms = {
    uWarpPinCount: { value: 0 },
    uWarpSourceLab: { value: Array.from({length: MAX_WARP_PINS}, () => new THREE.Vector3()) },
    uWarpWeights: { value: Array.from({length: MAX_WARP_PINS}, () => new THREE.Vector3()) },
    uWarpSigmas: { value: new Array(MAX_WARP_PINS).fill(1.0) },
  };

  // GLSL declarations: uniforms + Lab conversion + RBF evaluation.
  const warpGLSL = `
    const int MAX_WARP_PINS = 8;
    uniform int uWarpPinCount;
    uniform vec3 uWarpSourceLab[MAX_WARP_PINS];
    uniform vec3 uWarpWeights[MAX_WARP_PINS];
    uniform float uWarpSigmas[MAX_WARP_PINS];

    const vec3 WARP_D65 = vec3(0.95047, 1.0, 1.08883);

    float warpLabF(float t) {
      float delta3 = 0.00885645; // (6/29)^3
      float scale = 7.787037;    // 1/(3*(6/29)^2)
      return t > delta3 ? pow(t, 1.0 / 3.0) : t * scale + 4.0 / 29.0;
    }

    vec3 warpLinearRGBtoLab(vec3 rgb) {
      float x = 0.4124564 * rgb.r + 0.3575761 * rgb.g + 0.1804375 * rgb.b;
      float y = 0.2126729 * rgb.r + 0.7151522 * rgb.g + 0.0721750 * rgb.b;
      float z = 0.0193339 * rgb.r + 0.1191920 * rgb.g + 0.9503041 * rgb.b;
      float fx = warpLabF(x / WARP_D65.x);
      float fy = warpLabF(y / WARP_D65.y);
      float fz = warpLabF(z / WARP_D65.z);
      return vec3(1.16 * fy - 0.16, 5.0 * (fx - fy), 2.0 * (fy - fz));
    }

    float warpLabFInv(float t) {
      float delta = 6.0 / 29.0;
      return t > delta ? t * t * t : 3.0 * delta * delta * (t - 4.0 / 29.0);
    }

    vec3 warpLabToLinearRGB(vec3 lab) {
      float fy = (lab.x + 0.16) / 1.16;
      float fx = fy + lab.y / 5.0;
      float fz = fy - lab.z / 2.0;
      float x = WARP_D65.x * warpLabFInv(fx);
      float y = WARP_D65.y * warpLabFInv(fy);
      float z = WARP_D65.z * warpLabFInv(fz);
      float r =  3.2404542 * x - 1.5371385 * y - 0.4985314 * z;
      float g = -0.9692660 * x + 1.8760108 * y + 0.0415560 * z;
      float b =  0.0556434 * x - 0.2040259 * y + 1.0572252 * z;
      return clamp(vec3(r, g, b), 0.0, 1.0);
    }
  `;

  // Applied after brightness/contrast/saturation adjustment.
  // Accumulates the warp delta separately (matching Go's eval), so that
  // each pin's distance is computed from the original Lab color.
  const warpApply = `
    {
      if (uWarpPinCount > 0) {
        vec3 lab = warpLinearRGBtoLab(diffuseColor.rgb);
        vec3 warpDelta = vec3(0.0);
        for (int i = 0; i < MAX_WARP_PINS; i++) {
          if (i >= uWarpPinCount) break;
          vec3 diff = lab - uWarpSourceLab[i];
          float rSq = dot(diff, diff) / (uWarpSigmas[i] * uWarpSigmas[i]);
          if (rSq < 1.0) {
            float phi = exp(-4.5 * rSq);
            warpDelta += uWarpWeights[i] * phi;
          }
        }
        diffuseColor.rgb = warpLabToLinearRGB(lab + warpDelta);
      }
    }
  `;

  // --- JS-side RBF solver (mirrors Go's colorwarp.go) ---

  function hexToLab(hex: string): [number, number, number] | null {
    if (!/^#[0-9a-fA-F]{6}$/.test(hex)) return null;
    const r = srgbToLinear(parseInt(hex.slice(1, 3), 16) / 255);
    const g = srgbToLinear(parseInt(hex.slice(3, 5), 16) / 255);
    const b = srgbToLinear(parseInt(hex.slice(5, 7), 16) / 255);
    const x = 0.4124564*r + 0.3575761*g + 0.1804375*b;
    const y = 0.2126729*r + 0.7151522*g + 0.0721750*b;
    const z = 0.0193339*r + 0.1191920*g + 0.9503041*b;
    const delta = 6/29;
    const delta3 = delta*delta*delta;
    const f = (t: number) => t > delta3 ? Math.cbrt(t) : t/(3*delta*delta) + 4/29;
    const fx = f(x / 0.95047);
    const fy = f(y / 1.0);
    const fz = f(z / 1.08883);
    return [1.16*fy - 0.16, 5.0*(fx - fy), 2.0*(fy - fz)];
  }

  function jsGaussElim(A: number[][], b: number[]): number[] | null {
    const n = b.length;
    const aug = A.map((row, i) => [...row, b[i]]);
    for (let col = 0; col < n; col++) {
      let maxRow = col, maxVal = Math.abs(aug[col][col]);
      for (let row = col + 1; row < n; row++) {
        const v = Math.abs(aug[row][col]);
        if (v > maxVal) { maxVal = v; maxRow = row; }
      }
      if (maxVal < 1e-12) return null;
      [aug[col], aug[maxRow]] = [aug[maxRow], aug[col]];
      const pivot = aug[col][col];
      for (let row = col + 1; row < n; row++) {
        const factor = aug[row][col] / pivot;
        for (let j = col; j <= n; j++) aug[row][j] -= factor * aug[col][j];
      }
    }
    const x = new Array(n);
    for (let i = n - 1; i >= 0; i--) {
      x[i] = aug[i][n];
      for (let j = i + 1; j < n; j++) x[i] -= aug[i][j] * x[j];
      x[i] /= aug[i][i];
    }
    return x;
  }

  function computeAutoSigma(sources: [number, number, number][]): number {
    if (sources.length <= 1) return 0.3; // 30 delta-E / 100
    const dists: number[] = [];
    for (let i = 0; i < sources.length; i++) {
      for (let j = i + 1; j < sources.length; j++) {
        const dL = sources[i][0] - sources[j][0];
        const da = sources[i][1] - sources[j][1];
        const db = sources[i][2] - sources[j][2];
        dists.push(Math.sqrt(dL*dL + da*da + db*db));
      }
    }
    dists.sort((a, b) => a - b);
    let median = dists[Math.floor(dists.length / 2)];
    if (median < 0.05) median = 0.05;
    return median / 2;
  }

  // Last warp warning we logged, so re-solving on every pin edit doesn't spam
  // the console. Deliberately a plain `let` rather than $state:
  // solveAndUpdateWarpUniforms runs inside an $effect, and reading + writing the
  // same $state there throws at runtime.
  let lastWarpWarning = '';

  // There is no toast/status channel in this viewer, and the backend rejects the
  // same pin sets with an equivalent message when the run starts, so the console
  // is where an unsolvable warp surfaces. Previously these failures were silent:
  // the preview quietly dropped the warp while the run died with a raw
  // "singular matrix".
  function warnWarp(msg: string) {
    if (msg === lastWarpWarning) return;
    lastWarpWarning = msg;
    console.warn(`[${viewerId}] color warp: ${msg}`);
  }

  function solveAndUpdateWarpUniforms(pins: WarpPin[]) {
    // Keep the original pin indices so warnings match the numbering the user
    // (and the backend error) sees.
    const validIndices = pins
      .map((_, i) => i)
      .filter(i =>
        /^#[0-9a-fA-F]{6}$/.test(pins[i].sourceHex) && /^#[0-9a-fA-F]{6}$/.test(pins[i].targetHex)
      )
      .slice(0, MAX_WARP_PINS);
    const valid = validIndices.map(i => pins[i]);

    if (valid.length === 0) {
      warpUniforms.uWarpPinCount.value = 0;
      return;
    }

    const sources = valid.map(p => hexToLab(p.sourceHex)!);
    const targets = valid.map(p => hexToLab(p.targetHex)!);
    const deltas: [number, number, number][] = sources.map((s, i) => [
      targets[i][0] - s[0], targets[i][1] - s[1], targets[i][2] - s[2],
    ]);

    const defaultSigma = computeAutoSigma(sources);
    const sigmas = valid.map(p => p.sigma > 0 ? p.sigma / 100 : defaultSigma);

    // Near-duplicate sources make the Phi rows identical and the solve singular.
    // Mirror of duplicateSourcePins in colorwarp.go.
    for (let i = 0; i < valid.length; i++) {
      for (let j = i + 1; j < valid.length; j++) {
        const tol = Math.min(Math.min(sigmas[i], sigmas[j]) * 1e-3, MAX_DUP_LAB_DIST);
        const dL = sources[i][0] - sources[j][0];
        const da = sources[i][1] - sources[j][1];
        const db = sources[i][2] - sources[j][2];
        if (Math.sqrt(dL*dL + da*da + db*db) < tol) {
          warnWarp(`pins ${validIndices[i] + 1} and ${validIndices[j] + 1} have nearly identical source colors `
            + `(${valid[i].sourceHex.toUpperCase()} vs ${valid[j].sourceHex.toUpperCase()}); remove or adjust one. `
            + `The preview is showing unwarped colors and the run will fail with the same error.`);
          warpUniforms.uWarpPinCount.value = 0;
          return;
        }
      }
    }

    // Build Phi matrix: Gaussian with hard cutoff at reach radius.
    // phi(r) = exp(-4.5 * r²) for r < 1, else 0, where r = dist/sigma.
    const n = valid.length;
    const phi: number[][] = [];
    for (let i = 0; i < n; i++) {
      phi[i] = [];
      for (let j = 0; j < n; j++) {
        const dL = sources[i][0] - sources[j][0];
        const da = sources[i][1] - sources[j][1];
        const db = sources[i][2] - sources[j][2];
        const rSq = (dL*dL + da*da + db*db) / (sigmas[j] * sigmas[j]);
        phi[i][j] = rSq >= 1 ? 0 : Math.exp(-4.5 * rSq);
      }
    }

    // Solve for weights per channel.
    const weights: [number, number, number][] = Array.from({length: n}, () => [0, 0, 0]);
    for (let ch = 0; ch < 3; ch++) {
      const rhs = deltas.map(d => d[ch]);
      const w = jsGaussElim(phi, rhs);
      if (!w) {
        warnWarp(`the pin set has no solution (singular matrix on channel ${ch}); `
          + `check for duplicate or near-duplicate pin source colors. `
          + `The preview is showing unwarped colors and the run will fail with the same error.`);
        warpUniforms.uWarpPinCount.value = 0;
        return;
      }
      for (let i = 0; i < n; i++) weights[i][ch] = w[i];
    }

    // Update uniforms. The pin set solved, so a later failure warns again.
    lastWarpWarning = '';
    warpUniforms.uWarpPinCount.value = n;
    for (let i = 0; i < MAX_WARP_PINS; i++) {
      if (i < n) {
        warpUniforms.uWarpSourceLab.value[i].set(sources[i][0], sources[i][1], sources[i][2]);
        warpUniforms.uWarpWeights.value[i].set(weights[i][0], weights[i][1], weights[i][2]);
        warpUniforms.uWarpSigmas.value[i] = sigmas[i];
      }
    }
  }

  // stickerOnly: when true, fragments where the sticker isn't applied
  // (out of bounds, mask=0, or fully transparent atlas pixel) are
  // discarded, so the underlying base mesh shows through. Used for the
  // alpha-wrap overlay layer.
  // Per-face render classes, mirroring the backend's FaceRenderClass.
  const RENDER_CLASS_OPAQUE = 0;
  const RENDER_CLASS_CUTOUT = 1;
  const RENDER_CLASS_BLEND = 2;

  function createAdjustedMaterial(opts: THREE.MeshStandardMaterialParameters, stickerTex?: THREE.Texture | null, stickerOnly: boolean = false, renderClass: number = RENDER_CLASS_OPAQUE): THREE.MeshStandardMaterial {
    // Defaults tuned to match Orca's Phong look: roughness ~0.55 gives a
    // subtle specular lobe (Orca uses shininess=20), metalness=0 keeps colors
    // true-to-hue. Caller opts win on conflict.
    const mat = new THREE.MeshStandardMaterial({ roughness: 0.55, metalness: 0, ...opts });
    if (stickerOnly) {
      mat.transparent = true;
      mat.alphaTest = 0.001;
    } else if (renderClass === RENDER_CLASS_CUTOUT) {
      // Cutout: discard fully/mostly-transparent texels per-fragment but
      // keep depth writes on, so the opaque parts of a decal render
      // order-independently like any opaque surface. This is how a decal
      // on a transparent background draws correctly without classifying
      // the whole triangle as translucent.
      mat.transparent = false;
      mat.alphaTest = 0.5;
    } else if (renderClass === RENDER_CLASS_BLEND) {
      // Genuinely translucent material (glass/window): blend per-pixel
      // texture alpha and per-face vertex alpha. Disable depth writes so
      // back-facing translucent fragments don't occlude each other (the
      // opaque/cutout batches already wrote depth, which gates these
      // against opaque geometry). alphaTest still drops fully-transparent
      // pixels so they don't enter the blend.
      mat.transparent = true;
      mat.alphaTest = 0.01;
      mat.depthWrite = false;
    }
    const hasSticker = !!stickerTex;
    mat.onBeforeCompile = (shader) => {
      shader.uniforms.uBrightness = colorUniforms.uBrightness;
      shader.uniforms.uContrast = colorUniforms.uContrast;
      shader.uniforms.uSaturation = colorUniforms.uSaturation;
      shader.uniforms.uWarpPinCount = warpUniforms.uWarpPinCount;
      shader.uniforms.uWarpSourceLab = warpUniforms.uWarpSourceLab;
      shader.uniforms.uWarpWeights = warpUniforms.uWarpWeights;
      shader.uniforms.uWarpSigmas = warpUniforms.uWarpSigmas;

      // Sticker uniforms.
      shader.uniforms.uStickerAtlas = { value: stickerTex || null };
      shader.uniforms.uHasSticker = { value: hasSticker ? 1.0 : 0.0 };
      shader.uniforms.uStickerOnly = { value: stickerOnly ? 1.0 : 0.0 };

      // Prepend declarations.
      shader.fragmentShader = stickerGLSL + colorAdjustGLSL + warpGLSL + shader.fragmentShader;

      // Inject sticker varyings into vertex shader.
      if (hasSticker) {
        shader.vertexShader = shader.vertexShader.replace(
          'void main() {',
          'attribute vec2 aStickerUV;\nattribute float aStickerMask;\nattribute vec4 aStickerBounds;\nvarying vec2 vStickerUV;\nvarying float vStickerMask;\nvarying vec4 vStickerBounds;\nvoid main() {\n  vStickerUV = aStickerUV;\n  vStickerMask = aStickerMask;\n  vStickerBounds = aStickerBounds;',
        );
        shader.fragmentShader = 'varying vec2 vStickerUV;\nvarying float vStickerMask;\nvarying vec4 vStickerBounds;\n' + shader.fragmentShader;
      } else {
        shader.vertexShader = shader.vertexShader.replace(
          'void main() {',
          'varying vec2 vStickerUV;\nvarying float vStickerMask;\nvarying vec4 vStickerBounds;\nvoid main() {\n  vStickerUV = vec2(0.0);\n  vStickerMask = 0.0;\n  vStickerBounds = vec4(0.0);',
        );
        shader.fragmentShader = 'varying vec2 vStickerUV;\nvarying float vStickerMask;\nvarying vec4 vStickerBounds;\n' + shader.fragmentShader;
      }

      // Composite order: base color → sticker → color adjust → warp.
      shader.fragmentShader = shader.fragmentShader.replace(
        '#include <color_fragment>',
        '#include <color_fragment>\n' + stickerApply + '\n' + colorAdjustApply + '\n' + warpApply,
      );
    };
    return mat;
  }

  interface SceneData {
    meshes: { geometry: THREE.BufferGeometry; material: THREE.Material }[];
  }

  // Typed-array version of MeshData for fast numeric access.
  interface TypedMeshData {
    vertices: Float32Array;
    faces: Uint32Array;
    faceColors: Uint16Array;
    uvs: Float32Array | null;
    textures: string[] | null;
    faceTextureIdx: Int32Array | null;
    stickerUVs: Float32Array | null;
    stickerFaceMask: Uint8Array | null;
    stickerBounds: Float32Array | null; // per-face [minU,maxU,minV,maxV] atlas sub-region
    stickerAtlas: string | null;
    // baseColorAtlas: packed PNG atlas of per-triangle MaterialX
    // bake patches plus per-face-vertex UVs into the atlas. When
    // present, the input mesh renders textured (mapped through this
    // atlas) instead of via per-face flat colors.
    baseColorAtlas: BaseColorAtlas | null;
    // faceAlpha: per-face alpha (1 byte each, 0..255) for the input
    // preview. Combines material/base/vertex alpha but excludes
    // texture alpha (which the textured path blends per-pixel). Null
    // when every face is fully opaque.
    faceAlpha: Uint8Array | null;
    // faceRenderClass: per-face draw class — 0 = opaque (depth on, no
    // alpha test), 1 = cutout (per-fragment alpha test, depth on), 2 =
    // blend (alpha-blended, depth off). Derived from the material only;
    // the texture's per-pixel alpha is resolved per-fragment at draw
    // time. Null when every face is plain opaque.
    faceRenderClass: Uint8Array | null;
    // simColors: per-face print-simulation color (flat [r,g,b] per face,
    // uint16 0..255, same shape as faceColors). Each face carries its
    // cell's neighbor-blended effective color, so the print-sim preview
    // reads per-cell rather than as a global palette remap. Null when no
    // filament is translucent or the merge dropped cell provenance — the
    // renderer then falls back to the printSimColors LUT remap.
    simColors: Uint16Array | null;
  }

  interface BaseColorAtlas {
    image: string; // base64 with "png:" or "jpeg:" prefix, like Textures
    width: number;
    height: number;
    faceVertexUVs: Float32Array; // nFaces*6, [u,v] per face-vertex, [0,1]
  }

  // Fetch binary mesh data from the backend and parse directly into typed arrays.
  // Binary format (little-endian):
  //   Header: 5x uint32 (nVertices, nFaces, nColors, nUVs, nTexIdx)
  //   float32[nVertices], uint32[nFaces], uint16[nColors],
  //   float32[nUVs], int32[nTexIdx]
  //   uint32 nTextures, then for each: uint32 length + bytes
  async function fetchBinaryMesh(url: string): Promise<TypedMeshData> {
    const resp = await fetch(url);
    if (!resp.ok) {
      throw new Error(`fetch ${url} failed: ${resp.status} ${resp.statusText}`);
    }
    const buf = await resp.arrayBuffer();
    const view = new DataView(buf);
    let offset = 0;

    const nVerts = view.getUint32(offset, true); offset += 4;
    const nFaces = view.getUint32(offset, true); offset += 4;
    const nColors = view.getUint32(offset, true); offset += 4;
    const nUVs = view.getUint32(offset, true); offset += 4;
    const nTexIdx = view.getUint32(offset, true); offset += 4;

    const vertices = new Float32Array(buf, offset, nVerts); offset += nVerts * 4;
    const faces = new Uint32Array(buf, offset, nFaces); offset += nFaces * 4;
    const faceColors = new Uint16Array(buf, offset, nColors); offset += nColors * 2;

    // After uint16 colors, offset may not be 4-byte aligned.
    // Use slice copies for subsequent arrays to handle any alignment.
    let uvs: Float32Array | null = null;
    if (nUVs > 0) {
      uvs = new Float32Array(buf.slice(offset, offset + nUVs * 4)); offset += nUVs * 4;
    }

    let faceTextureIdx: Int32Array | null = null;
    if (nTexIdx > 0) {
      faceTextureIdx = new Int32Array(buf.slice(offset, offset + nTexIdx * 4)); offset += nTexIdx * 4;
    }

    const nTex = view.getUint32(offset, true); offset += 4;
    let textures: string[] | null = null;
    if (nTex > 0) {
      textures = [];
      const decoder = new TextDecoder();
      for (let i = 0; i < nTex; i++) {
        const len = view.getUint32(offset, true); offset += 4;
        const bytes = new Uint8Array(buf, offset, len);
        textures.push(decoder.decode(bytes));
        offset += len;
      }
    }

    // Sticker overlay section (optional, appended after textures).
    let stickerUVs: Float32Array | null = null;
    let stickerFaceMask: Uint8Array | null = null;
    let stickerBounds: Float32Array | null = null;
    let stickerAtlas: string | null = null;

    if (offset < buf.byteLength) {
      const hasSticker = view.getUint32(offset, true); offset += 4;
      if (hasSticker === 1) {
        const nStickerUVs = view.getUint32(offset, true); offset += 4;
        stickerUVs = new Float32Array(buf.slice(offset, offset + nStickerUVs * 4)); offset += nStickerUVs * 4;
        const nStickerMask = view.getUint32(offset, true); offset += 4;
        stickerFaceMask = new Uint8Array(buf.slice(offset, offset + nStickerMask)); offset += nStickerMask;
        const nStickerBounds = view.getUint32(offset, true); offset += 4;
        stickerBounds = new Float32Array(buf.slice(offset, offset + nStickerBounds * 4)); offset += nStickerBounds * 4;
        const decoder2 = new TextDecoder();
        const atlasLen = view.getUint32(offset, true); offset += 4;
        const atlasBytes = new Uint8Array(buf, offset, atlasLen);
        stickerAtlas = decoder2.decode(atlasBytes);
        offset += atlasLen;
      }
    }

    // MaterialX preview atlas (optional).
    let baseColorAtlas: BaseColorAtlas | null = null;
    if (offset < buf.byteLength) {
      const hasAtlas = view.getUint32(offset, true); offset += 4;
      if (hasAtlas === 1) {
        const width = view.getUint32(offset, true); offset += 4;
        const height = view.getUint32(offset, true); offset += 4;
        const nUVs = view.getUint32(offset, true); offset += 4;
        const faceVertexUVs = new Float32Array(buf.slice(offset, offset + nUVs * 4));
        offset += nUVs * 4;
        const imgLen = view.getUint32(offset, true); offset += 4;
        const decoder = new TextDecoder();
        const image = decoder.decode(new Uint8Array(buf, offset, imgLen));
        offset += imgLen;
        baseColorAtlas = { image, width, height, faceVertexUVs };
      }
    }

    // Per-face alpha (optional).
    let faceAlpha: Uint8Array | null = null;
    if (offset < buf.byteLength) {
      const hasAlpha = view.getUint32(offset, true); offset += 4;
      if (hasAlpha === 1) {
        const nAlpha = view.getUint32(offset, true); offset += 4;
        faceAlpha = new Uint8Array(buf.slice(offset, offset + nAlpha)); offset += nAlpha;
      }
    }

    // Per-face render class (optional): 0=opaque, 1=cutout, 2=blend.
    let faceRenderClass: Uint8Array | null = null;
    if (offset < buf.byteLength) {
      const hasClass = view.getUint32(offset, true); offset += 4;
      if (hasClass === 1) {
        const nClass = view.getUint32(offset, true); offset += 4;
        faceRenderClass = new Uint8Array(buf.slice(offset, offset + nClass)); offset += nClass;
      }
    }

    // Per-face print-simulation colors (optional): uint16 [r,g,b] per face.
    // slice-copy to sidestep any 2-byte misalignment left by prior sections.
    let simColors: Uint16Array | null = null;
    if (offset < buf.byteLength) {
      const hasSim = view.getUint32(offset, true); offset += 4;
      if (hasSim === 1) {
        const nSim = view.getUint32(offset, true); offset += 4;
        simColors = new Uint16Array(buf.slice(offset, offset + nSim * 2)); offset += nSim * 2;
      }
    }

    return { vertices, faces, faceColors, uvs, textures, faceTextureIdx, stickerUVs, stickerFaceMask, stickerBounds, stickerAtlas, baseColorAtlas, faceAlpha, faceRenderClass, simColors };
  }

  function hasTextures(td: TypedMeshData): boolean {
    return !!(td.textures && td.uvs && td.faceTextureIdx);
  }

  // Load the MaterialX preview atlas with nearest-neighbor filtering
  // so each fragment reads exactly one baked texel — no bilinear
  // smoothing between adjacent samples. Each per-triangle patch's
  // discrete colors stay crisp, which makes the preview match the
  // dithered output's discrete-cell look more closely.
  async function loadAtlasTexture(encoded: string): Promise<THREE.Texture> {
    const tex = await loadTexture(encoded);
    tex.minFilter = THREE.NearestFilter;
    tex.magFilter = THREE.NearestFilter;
    tex.generateMipmaps = false;
    tex.needsUpdate = true;
    return tex;
  }

  async function loadTexture(encoded: string): Promise<THREE.Texture> {
    let mime = 'image/jpeg';
    let base64 = encoded;
    if (encoded.startsWith('png:')) {
      mime = 'image/png';
      base64 = encoded.slice(4);
    } else if (encoded.startsWith('jpeg:')) {
      base64 = encoded.slice(5);
    }
    const dataUrl = `data:${mime};base64,${base64}`;
    const loader = new THREE.TextureLoader();
    const tex = await loader.loadAsync(dataUrl);
    tex.flipY = false;
    tex.colorSpace = THREE.SRGBColorSpace;
    return tex;
  }

  // Unpack indexed face positions into a non-indexed flat array.
  function unpackPositions(td: TypedMeshData, faceIndices: Uint32Array): Float32Array {
    const { vertices, faces } = td;
    const positions = new Float32Array(faceIndices.length * 9);
    for (let i = 0; i < faceIndices.length; i++) {
      const f = faceIndices[i];
      const i0 = faces[f * 3] * 3;
      const i1 = faces[f * 3 + 1] * 3;
      const i2 = faces[f * 3 + 2] * 3;
      const o = i * 9;

      positions[o]     = vertices[i0];
      positions[o + 1] = vertices[i0 + 1];
      positions[o + 2] = vertices[i0 + 2];
      positions[o + 3] = vertices[i1];
      positions[o + 4] = vertices[i1 + 1];
      positions[o + 5] = vertices[i1 + 2];
      positions[o + 6] = vertices[i2];
      positions[o + 7] = vertices[i2 + 1];
      positions[o + 8] = vertices[i2 + 2];
    }
    return positions;
  }

  // Convert sRGB [0,1] to linear [0,1]. Three.js treats vertex colors as
  // linear, so we must do this conversion ourselves (unlike textures which
  // have colorSpace = SRGBColorSpace and are converted by the GPU).
  function srgbToLinear(c: number): number {
    return c <= 0.04045 ? c / 12.92 : Math.pow((c + 0.055) / 1.055, 2.4);
  }

  // Unpack per-face colors into a per-vertex color array (linear
  // space). Returns 3 floats per vertex when faceAlpha is absent; 4
  // floats per vertex (RGBA) when present, so alpha-blended materials
  // can use the per-face alpha straight from the buffer.
  // Return the per-face color array to render: the mesh's baked nominal
  // colors, or — when the print-simulation toggle is on and a color map is
  // supplied — the same array with each nominal palette color swapped for its
  // TD-effective color. Faces whose color matches no palette entry (fallback
  // grey) pass through unchanged. Returns the original array (no copy) when no
  // remap applies, so the common path stays allocation-free.
  function resolveFaceColors(td: TypedMeshData): Uint16Array {
    const fc = td.faceColors;
    if (!printSim) return fc;
    // Prefer the per-cell sim buffer that rode along with the mesh: each
    // face already carries its neighbor-blended effective color, so no LUT
    // remap is needed. Falls back to the global printSimColors remap when
    // the buffer is absent (opaque palette or stale merge without cell
    // provenance).
    if (td.simColors && td.simColors.length === fc.length) return td.simColors;
    if (!printSimColors || printSimColors.size === 0) return fc;
    const out = new Uint16Array(fc.length);
    for (let i = 0; i + 2 < fc.length; i += 3) {
      const key = (fc[i] << 16) | (fc[i + 1] << 8) | fc[i + 2];
      const eff = printSimColors.get(key);
      if (eff) {
        out[i] = eff[0]; out[i + 1] = eff[1]; out[i + 2] = eff[2];
      } else {
        out[i] = fc[i]; out[i + 1] = fc[i + 1]; out[i + 2] = fc[i + 2];
      }
    }
    return out;
  }

  function unpackFaceColors(td: TypedMeshData, faceIndices: Uint32Array, faceColorsSource?: Uint16Array): { array: Float32Array; itemSize: 3 | 4 } {
    const faceColors = faceColorsSource ?? td.faceColors;
    const { faceAlpha } = td;
    if (faceAlpha) {
      const colors = new Float32Array(faceIndices.length * 12);
      for (let i = 0; i < faceIndices.length; i++) {
        const f = faceIndices[i];
        const r = srgbToLinear(faceColors[f * 3] / 255);
        const g = srgbToLinear(faceColors[f * 3 + 1] / 255);
        const b = srgbToLinear(faceColors[f * 3 + 2] / 255);
        const a = faceAlpha[f] / 255;
        const o = i * 12;
        colors[o]      = r; colors[o + 1]  = g; colors[o + 2]  = b; colors[o + 3]  = a;
        colors[o + 4]  = r; colors[o + 5]  = g; colors[o + 6]  = b; colors[o + 7]  = a;
        colors[o + 8]  = r; colors[o + 9]  = g; colors[o + 10] = b; colors[o + 11] = a;
      }
      return { array: colors, itemSize: 4 };
    }
    const colors = new Float32Array(faceIndices.length * 9);
    for (let i = 0; i < faceIndices.length; i++) {
      const f = faceIndices[i];
      const r = srgbToLinear(faceColors[f * 3] / 255);
      const g = srgbToLinear(faceColors[f * 3 + 1] / 255);
      const b = srgbToLinear(faceColors[f * 3 + 2] / 255);
      const o = i * 9;
      colors[o]     = r; colors[o + 1] = g; colors[o + 2] = b;
      colors[o + 3] = r; colors[o + 4] = g; colors[o + 5] = b;
      colors[o + 6] = r; colors[o + 7] = g; colors[o + 8] = b;
    }
    return { array: colors, itemSize: 3 };
  }

  // Build a 4-component RGBA vertex color where RGB is white and A
  // carries per-face alpha. Used by textured / atlas batches in the
  // alpha-blend pipeline so the texture color passes through
  // unchanged while per-face alpha multiplies the texture's alpha.
  function unpackFaceAlphaWhiteRGBA(faceAlpha: Uint8Array, faceIndices: Uint32Array): Float32Array {
    const out = new Float32Array(faceIndices.length * 12);
    for (let i = 0; i < faceIndices.length; i++) {
      const a = faceAlpha[faceIndices[i]] / 255;
      const o = i * 12;
      out[o]     = 1; out[o + 1]  = 1; out[o + 2]  = 1; out[o + 3]  = a;
      out[o + 4] = 1; out[o + 5]  = 1; out[o + 6]  = 1; out[o + 7]  = a;
      out[o + 8] = 1; out[o + 9]  = 1; out[o + 10] = 1; out[o + 11] = a;
    }
    return out;
  }

  // Unpack per-face-vertex UVs into a non-indexed per-vertex UV
  // array (Three.js BufferGeometry 'uv' attribute layout).
  function unpackFaceVertexUVs(faceVertexUVs: Float32Array, faceIndices: Uint32Array): Float32Array {
    const out = new Float32Array(faceIndices.length * 6);
    for (let i = 0; i < faceIndices.length; i++) {
      const f = faceIndices[i];
      const src = f * 6;
      const o = i * 6;
      for (let c = 0; c < 6; c++) out[o + c] = faceVertexUVs[src + c];
    }
    return out;
  }

  // Unpack per-face sticker UVs, mask, and atlas bounds for a subset of faces.
  // Returns null if no faces in the group have stickers.
  function unpackStickerData(td: TypedMeshData, faceIndices: Uint32Array): { uvs: Float32Array; mask: Float32Array; bounds: Float32Array } | null {
    if (!td.stickerUVs || !td.stickerFaceMask || !td.stickerBounds) return null;
    let hasAny = false;
    const uvs = new Float32Array(faceIndices.length * 6);
    const mask = new Float32Array(faceIndices.length * 3);
    // Per-vertex bounds (vec4: minU, maxU, minV, maxV) — same for all 3 verts of a face.
    const bounds = new Float32Array(faceIndices.length * 12);
    for (let i = 0; i < faceIndices.length; i++) {
      const f = faceIndices[i];
      const m = td.stickerFaceMask[f];
      if (m) hasAny = true;
      mask[i * 3] = m; mask[i * 3 + 1] = m; mask[i * 3 + 2] = m;
      const srcOff = f * 6;
      const dstOff = i * 6;
      uvs[dstOff]     = td.stickerUVs[srcOff];
      uvs[dstOff + 1] = td.stickerUVs[srcOff + 1];
      uvs[dstOff + 2] = td.stickerUVs[srcOff + 2];
      uvs[dstOff + 3] = td.stickerUVs[srcOff + 3];
      uvs[dstOff + 4] = td.stickerUVs[srcOff + 4];
      uvs[dstOff + 5] = td.stickerUVs[srcOff + 5];
      // Same bounds for all 3 vertices of this face.
      const bSrc = f * 4;
      const b0 = td.stickerBounds[bSrc];
      const b1 = td.stickerBounds[bSrc + 1];
      const b2 = td.stickerBounds[bSrc + 2];
      const b3 = td.stickerBounds[bSrc + 3];
      for (let v = 0; v < 3; v++) {
        const bDst = (i * 3 + v) * 4;
        bounds[bDst] = b0; bounds[bDst + 1] = b1;
        bounds[bDst + 2] = b2; bounds[bDst + 3] = b3;
      }
    }
    if (!hasAny) return null;
    return { uvs, mask, bounds };
  }

  // GLSL for sticker compositing — declarations prepended to fragment shader.
  const stickerGLSL = `
    uniform sampler2D uStickerAtlas;
    uniform float uHasSticker;
    uniform float uStickerOnly;
  `;
  // Applied after #include <color_fragment>, before color adjustment.
  // Skip compositing when the interpolated UV falls outside this decal's
  // atlas region — matches the voxelizer, which samples transparent for
  // out-of-range UVs instead of stretching edge pixels.
  //
  // In sticker-only mode (alpha-wrap overlay), the diffuseColor of
  // fragments not covered by an opaque sticker is meaningless — they're
  // black filler that should let the underlying base mesh show through.
  // We `discard` immediately rather than letting the rest of the
  // fragment pipeline (color adjust, warp) run on those pixels and then
  // get clipped by alphaTest.
  const stickerApply = `
    {
      float stickerAlpha = 0.0;
      if (uHasSticker > 0.5 && vStickerMask > 0.5 &&
          vStickerUV.x >= vStickerBounds.x && vStickerUV.x <= vStickerBounds.y &&
          vStickerUV.y >= vStickerBounds.z && vStickerUV.y <= vStickerBounds.w) {
        vec4 sc = texture2D(uStickerAtlas, vStickerUV);
        diffuseColor.rgb = mix(diffuseColor.rgb, sc.rgb, sc.a);
        stickerAlpha = sc.a;
      }
      if (uStickerOnly > 0.5) {
        if (stickerAlpha < 0.001) discard;
        diffuseColor.a = stickerAlpha;
      }
    }
  `;

  // Build all-faces index for the common case of no texture grouping.
  function allFaceIndices(nFaces: number): Uint32Array {
    const indices = new Uint32Array(nFaces);
    for (let i = 0; i < nFaces; i++) indices[i] = i;
    return indices;
  }

  // Load sticker atlas texture if present in mesh data.
  async function loadStickerAtlas(td: TypedMeshData): Promise<THREE.Texture | null> {
    if (!td.stickerAtlas) return null;
    const tex = await loadTexture(td.stickerAtlas);
    tex.premultiplyAlpha = false;
    return tex;
  }

  // Add sticker UV, mask, and bounds attributes to a geometry for a face group.
  function applyStickerAttributes(geo: THREE.BufferGeometry, td: TypedMeshData, faceIndices: Uint32Array): void {
    const sd = unpackStickerData(td, faceIndices);
    if (sd) {
      geo.setAttribute('aStickerUV', new THREE.BufferAttribute(sd.uvs, 2));
      geo.setAttribute('aStickerMask', new THREE.BufferAttribute(sd.mask, 1));
      geo.setAttribute('aStickerBounds', new THREE.BufferAttribute(sd.bounds, 4));
    }
  }

  async function buildTexturedScene(td: TypedMeshData): Promise<SceneData> {
    const textures = td.textures!;
    const uvs = td.uvs!;
    const faceTexIdx = td.faceTextureIdx!;
    const faces = td.faces;
    const nFaces = faces.length / 3;
    const fr = td.faceRenderClass;

    const stickerAtlasTex = await loadStickerAtlas(td);

    // Group faces by (texture index, render class). Cutout faces alpha-test
    // per-fragment while still writing depth; blend faces need a separate
    // depth-write-off draw call so back-facing translucent geometry doesn't
    // occlude itself as triangle draw order flips with the camera.
    type Group = { texId: number; renderClass: number; faces: number[] };
    const groups = new Map<string, Group>();
    for (let f = 0; f < nFaces; f++) {
      const texId = faceTexIdx[f];
      const renderClass = fr ? fr[f] : RENDER_CLASS_OPAQUE;
      const key = `${texId}|${renderClass}`;
      let g = groups.get(key);
      if (!g) { g = { texId, renderClass, faces: [] }; groups.set(key, g); }
      g.faces.push(f);
    }

    const meshes: SceneData['meshes'] = [];

    for (const { texId, renderClass, faces: faceList } of groups.values()) {
      const faceIndices = new Uint32Array(faceList);
      const positions = unpackPositions(td, faceIndices);

      if (texId >= 0 && texId < textures.length && textures[texId]) {
        // Textured group: use UV-mapped material.
        const faceUvs = new Float32Array(faceIndices.length * 6);

        for (let i = 0; i < faceIndices.length; i++) {
          const f = faceIndices[i];
          const i0 = faces[f * 3];
          const i1 = faces[f * 3 + 1];
          const i2 = faces[f * 3 + 2];

          faceUvs[i * 6]     = uvs[i0 * 2];
          faceUvs[i * 6 + 1] = uvs[i0 * 2 + 1];
          faceUvs[i * 6 + 2] = uvs[i1 * 2];
          faceUvs[i * 6 + 3] = uvs[i1 * 2 + 1];
          faceUvs[i * 6 + 4] = uvs[i2 * 2];
          faceUvs[i * 6 + 5] = uvs[i2 * 2 + 1];
        }

        const geo = new THREE.BufferGeometry();
        geo.setAttribute('position', new THREE.BufferAttribute(positions, 3));
        geo.setAttribute('uv', new THREE.BufferAttribute(faceUvs, 2));
        applyStickerAttributes(geo, td, faceIndices);
        geo.computeVertexNormals();

        const tex = await loadTexture(textures[texId]);
        const opts: THREE.MeshStandardMaterialParameters = { map: tex };
        if (renderClass === RENDER_CLASS_BLEND && td.faceAlpha) {
          // Multiply texture alpha by per-face alpha via white-RGB
          // vertex color so the texture color passes through.
          const colorAttr = unpackFaceAlphaWhiteRGBA(td.faceAlpha, faceIndices);
          geo.setAttribute('color', new THREE.BufferAttribute(colorAttr, 4));
          opts.vertexColors = true;
        }
        const mat = createAdjustedMaterial(opts, stickerAtlasTex, false, renderClass);
        meshes.push({ geometry: geo, material: mat });
      } else {
        // Untextured group: prefer the MaterialX atlas when present
        // (each face has its own bake patch), else fall back to the
        // per-face flat color path.
        const geo = new THREE.BufferGeometry();
        geo.setAttribute('position', new THREE.BufferAttribute(positions, 3));
        applyStickerAttributes(geo, td, faceIndices);
        geo.computeVertexNormals();

        if (td.baseColorAtlas) {
          const atlas = td.baseColorAtlas;
          const uv = unpackFaceVertexUVs(atlas.faceVertexUVs, faceIndices);
          geo.setAttribute('uv', new THREE.BufferAttribute(uv, 2));
          const tex = await loadAtlasTexture(atlas.image);
          const opts: THREE.MeshStandardMaterialParameters = { map: tex };
          if (renderClass === RENDER_CLASS_BLEND && td.faceAlpha) {
            const colorAttr = unpackFaceAlphaWhiteRGBA(td.faceAlpha, faceIndices);
            geo.setAttribute('color', new THREE.BufferAttribute(colorAttr, 4));
            opts.vertexColors = true;
          }
          const mat = createAdjustedMaterial(opts, stickerAtlasTex, false, renderClass);
          meshes.push({ geometry: geo, material: mat });
        } else {
          const { array, itemSize } = unpackFaceColors(td, faceIndices);
          geo.setAttribute('color', new THREE.BufferAttribute(array, itemSize));
          const mat = createAdjustedMaterial({ vertexColors: true, flatShading: true }, stickerAtlasTex, false, renderClass);
          meshes.push({ geometry: geo, material: mat });
        }
      }
    }

    return { meshes };
  }

  async function buildFaceColorScene(td: TypedMeshData, stickerOnly: boolean = false): Promise<SceneData> {
    const nFaces = td.faces.length / 3;
    const stickerAtlasTex = await loadStickerAtlas(td);
    const fr = td.faceRenderClass;
    // Nominal or TD-effective per-face colors depending on the print-sim toggle.
    const faceColorsSource = resolveFaceColors(td);

    // Split by render class so opaque/cutout faces keep writing depth and
    // only blend faces draw in their own depthWrite=false pass. When no
    // class info is present (output mesh, or fully opaque input),
    // everything falls into the single opaque pass.
    const classLists: number[][] = [[], [], []];
    for (let f = 0; f < nFaces; f++) {
      classLists[fr ? fr[f] : RENDER_CLASS_OPAQUE].push(f);
    }

    const meshes: SceneData['meshes'] = [];
    for (let renderClass = 0; renderClass < classLists.length; renderClass++) {
      const faceList = classLists[renderClass];
      if (faceList.length === 0) continue;
      const faceIndices = new Uint32Array(faceList);
      const positions = unpackPositions(td, faceIndices);

      const geo = new THREE.BufferGeometry();
      geo.setAttribute('position', new THREE.BufferAttribute(positions, 3));
      applyStickerAttributes(geo, td, faceIndices);
      geo.computeVertexNormals();

      if (td.baseColorAtlas) {
        const atlas = td.baseColorAtlas;
        const uv = unpackFaceVertexUVs(atlas.faceVertexUVs, faceIndices);
        geo.setAttribute('uv', new THREE.BufferAttribute(uv, 2));
        const tex = await loadAtlasTexture(atlas.image);
        const opts: THREE.MeshStandardMaterialParameters = { map: tex };
        if (renderClass === RENDER_CLASS_BLEND && td.faceAlpha) {
          const colorAttr = unpackFaceAlphaWhiteRGBA(td.faceAlpha, faceIndices);
          geo.setAttribute('color', new THREE.BufferAttribute(colorAttr, 4));
          opts.vertexColors = true;
        }
        const mat = createAdjustedMaterial(opts, stickerAtlasTex, stickerOnly, renderClass);
        meshes.push({ geometry: geo, material: mat });
      } else {
        const { array, itemSize } = unpackFaceColors(td, faceIndices, faceColorsSource);
        geo.setAttribute('color', new THREE.BufferAttribute(array, itemSize));
        const mat = createAdjustedMaterial({ vertexColors: true, flatShading: true }, stickerAtlasTex, stickerOnly, renderClass);
        meshes.push({ geometry: geo, material: mat });
      }
    }
    return { meshes };
  }

  function computeModelBounds(td: TypedMeshData) {
    const verts = td.vertices;
    if (verts.length === 0) {
      return { center: [0, 0, 0] as [number, number, number], size: 0 };
    }
    let minX = Infinity, minY = Infinity, minZ = Infinity;
    let maxX = -Infinity, maxY = -Infinity, maxZ = -Infinity;
    for (let i = 0; i < verts.length; i += 3) {
      const x = verts[i], y = verts[i + 1], z = verts[i + 2];
      if (x < minX) minX = x; if (x > maxX) maxX = x;
      if (y < minY) minY = y; if (y > maxY) maxY = y;
      if (z < minZ) minZ = z; if (z > maxZ) maxZ = z;
    }
    const center: [number, number, number] = [(minX + maxX) / 2, (minY + maxY) / 2, (minZ + maxZ) / 2];
    const size = Math.max(maxX - minX, maxY - minY, maxZ - minZ);
    return { center, size };
  }

  function computeCameraSetup(td: TypedMeshData): { position: [number, number, number]; target: [number, number, number]; near: number; far: number } {
    const { center, size: rawSize } = computeModelBounds(td);
    const size = Math.max(rawSize, 1e-4); // prevent degenerate camera for zero-size models
    const dist = size * 1.5;
    // Camera looks with X left-to-right, Y front-to-back, Z bottom-to-top.
    // Position: offset in +X, -Y (toward viewer), +Z (above).
    return {
      position: [center[0] + dist * 0.3, center[1] - dist * 0.8, center[2] + dist * 0.5],
      target: center,
      near: size * 0.001,
      far: size * 10000,
    };
  }

  function disposeScene(scene: SceneData | null) {
    if (!scene) return;
    for (const m of scene.meshes) {
      m.geometry.dispose();
      if (m.material instanceof THREE.MeshStandardMaterial && m.material.map) {
        m.material.map.dispose();
      }
      m.material.dispose();
    }
  }

  let faceCount = $state(0);

  function formatSI(n: number): string {
    if (n >= 1e6) return (n / 1e6).toPrecision(3) + 'M';
    if (n >= 1e3) return (n / 1e3).toPrecision(3) + 'k';
    return n.toString();
  }

  let scene = $state<SceneData | null>(null);
  let overlayScene = $state<SceneData | null>(null);
  let overlayGroupRef = $state<THREE.Group | undefined>(undefined);
  let cameraSetup = $state<{ position: [number, number, number]; target: [number, number, number]; near: number; far: number } | null>(null);
  let controlsRef = $state<OrbitControlsImpl | undefined>(undefined);
  // View-space light refs: lights and their shared target are children of the
  // camera; a $effect wires each light to target the in-camera Object3D so the
  // light direction tracks the view (matches Orca's view-space shading).
  let keyLightRef = $state<THREE.DirectionalLight | undefined>(undefined);
  let fillLightRef = $state<THREE.DirectionalLight | undefined>(undefined);
  let lightTargetRef = $state<THREE.Object3D | undefined>(undefined);
  // The effect re-runs as each bind:ref resolves on mount; the final run
  // (when all three are defined) is what actually wires the targets.
  $effect(() => {
    if (lightTargetRef && keyLightRef) keyLightRef.target = lightTargetRef;
    if (lightTargetRef && fillLightRef) fillLightRef.target = lightTargetRef;
  });

  // Hidden-line mode wants pale versions of the real colors, not flat white.
  // Clone each real material and make it translucent so it blends over the
  // white solid pass (40% real + 60% white = pale). Cloning avoids mutating
  // the colored scene materials in place (they own their textures/build path).
  // clone() copies the map *reference*, so disposing a clone won't free the
  // shared texture — disposeScene() still owns those.
  //   The pale pass is transparent, so Three draws it after the opaque white
  //   and wireframe passes. Give it the same polygonOffset as the white base
  //   so its depth is pushed back to match: it still draws over the faces
  //   (only the further-back white depth is there), but at the line fragments
  //   the un-offset wireframe already wrote nearer depth, so the pale pass
  //   fails the depth test there and the lines stay crisp black.
  let paleMaterials = $state<THREE.Material[]>([]);
  $effect(() => {
    const s = scene;
    const pales = s
      ? s.meshes.map((m) => {
          const p = m.material.clone();
          p.transparent = true;
          p.opacity = 0.4;
          p.depthWrite = false;
          p.polygonOffset = true;
          p.polygonOffsetFactor = 1;
          p.polygonOffsetUnits = 1;
          return p;
        })
      : [];
    paleMaterials = pales;
    return () => {
      for (const p of pales) p.dispose();
    };
  });

  let buildId = 0;
  // Cache of the last parsed mesh, keyed by its URL. Lets the print-sim
  // toggle re-color the output mesh from memory without re-fetching (mesh
  // URLs are monotonic per run, so a new run always misses the cache).
  let cachedTd: TypedMeshData | null = null;
  let cachedTdUrl: string | undefined;

  $effect(() => {
    const url = meshUrl;
    // Read the print-sim inputs so toggling / palette changes re-run this
    // effect and rebuild the scene with the recolored buffer.
    void printSim;
    void printSimColors;
    const prev = untrack(() => scene);
    const myId = ++buildId;

    // Build the scene from a parsed mesh, applying camera setup on first load.
    // The body is untracked: on the cache-hit path it runs synchronously
    // inside this $effect, and its sharedCamera reads would otherwise become
    // effect dependencies — rotating writes sharedCamera every frame, which
    // would re-trigger a full scene rebuild per frame. The effect's inputs
    // are exactly the ones read above (meshUrl, printSim, printSimColors).
    const buildFrom = (td: TypedMeshData, t0: number) => untrack(() => {
      if (myId !== buildId) return;
      faceCount = td.faces.length / 3;

      // If no viewer has set up the camera yet, compute initial pose from
      // this mesh's geometry. Otherwise, use the shared camera state.
      if (!sharedCamera.initialized) {
        const setup = computeCameraSetup(td);
        sharedCamera.posX = setup.position[0];
        sharedCamera.posY = setup.position[1];
        sharedCamera.posZ = setup.position[2];
        sharedCamera.near = setup.near;
        sharedCamera.far = setup.far;
        sharedCamera.targetX = setup.target[0];
        sharedCamera.targetY = setup.target[1];
        sharedCamera.targetZ = setup.target[2];
        sharedCamera.initialized = true;
        ++sharedCamera.generation;
      }
      cameraSetup = {
        position: [sharedCamera.posX, sharedCamera.posY, sharedCamera.posZ],
        target: [sharedCamera.targetX, sharedCamera.targetY, sharedCamera.targetZ],
        near: sharedCamera.near,
        far: sharedCamera.far,
      };
      appliedGen = sharedCamera.generation;
      // Suppress handleControlsChange during OrbitControls mount so it
      // doesn't write the freshly-applied values back to sharedCamera.
      mountSyncing = true;
      requestAnimationFrame(() => requestAnimationFrame(() => { mountSyncing = false; }));

      const builder = hasTextures(td) ? buildTexturedScene(td) : buildFaceColorScene(td);
      builder.then((s) => {
        log(`[${viewerId}] ${faceCount} triangles ready in ${(performance.now() - t0).toFixed(0)}ms`);
        if (myId === buildId) {
          scene = s;
          disposeScene(prev);
        } else {
          disposeScene(s);
        }
      });
    });

    if (url) {
      const t0 = performance.now();
      // Recolor from cache (toggle flip) instead of refetching the mesh.
      if (cachedTd && cachedTdUrl === url) {
        buildFrom(cachedTd, t0);
      } else {
        fetchBinaryMesh(url).then((td) => {
          if (myId !== buildId) return;
          cachedTd = td;
          cachedTdUrl = url;
          buildFrom(td, t0);
        }).catch((err) => {
          console.error(`[${viewerId}] mesh load error:`, err);
        });
      }
    } else {
      scene = null;
      // Keep cameraSetup around so the Canvas can remount with the current
      // shared camera state rather than re-deriving from mesh geometry.
      if (!sharedCamera.initialized) cameraSetup = null;
      faceCount = 0;
      disposeScene(prev);
    }

    return () => {
      disposeScene(untrack(() => scene));
    };
  });

  // Build the overlay scene (alpha-wrap sticker carrier). The overlay's
  // geometry has no per-vertex texture/UV — it's a wrap mesh, so we use
  // the face-color path. The sticker shader picks up StickerUVs/atlas
  // from the same mechanism the main mesh uses; only the geometry differs.
  let overlayBuildId = 0;
  $effect(() => {
    const url = overlayMeshUrl;
    const prev = untrack(() => overlayScene);
    const myId = ++overlayBuildId;
    if (url) {
      fetchBinaryMesh(url).then((td) => {
        if (myId !== overlayBuildId) return;
        buildFaceColorScene(td, true).then((s) => {
          if (myId === overlayBuildId) {
            overlayScene = s;
            disposeScene(prev);
          } else {
            disposeScene(s);
          }
        });
      }).catch((err) => {
        console.error(`[${viewerId}] overlay mesh load error:`, err);
      });
    } else {
      overlayScene = null;
      disposeScene(prev);
    }
    return () => {
      disposeScene(untrack(() => overlayScene));
    };
  });

  // Cut-plane preview quad. Built reactively from the cutPlane prop so
  // it tracks the Split slider in real time. Geometry corners are
  // origin ± hU·u ± hV·v; material is translucent and double-sided
  // with depthWrite off so the underlying mesh remains visible. No
  // normals are computed because MeshBasicMaterial is unlit.
  //
  // cutPlaneRev increments on every (re)build so the Invalidator can
  // trigger a Threlte render via a cheap monotonic key instead of
  // stringifying the prop on every parent render. Update it via
  // untrack() because `cutPlaneRev = cutPlaneRev + 1` would otherwise
  // self-track inside this $effect — Svelte 5 sees the read on the
  // RHS and tracks it as a dep, the write retriggers the effect, and
  // the effect trips `effect_update_depth_exceeded`. The thrown error
  // aborts mount partway, which manifests as the File menu not wiring
  // up and `ListPrinters()` never resolving.
  let cutPlaneGeo = $state<THREE.BufferGeometry | null>(null);
  let cutPlaneMat = $state<THREE.MeshBasicMaterial | null>(null);
  let cutPlaneRev = $state(0);
  function bumpCutPlaneRev() {
    cutPlaneRev = untrack(() => cutPlaneRev) + 1;
  }
  $effect(() => {
    const cp = cutPlane;
    if (!cp) {
      cutPlaneGeo = null;
      cutPlaneMat = null;
      bumpCutPlaneRev();
      return;
    }
    // Pad slightly so the plane visibly extends past the model.
    const hU = cp.halfExtentU * 1.1;
    const hV = cp.halfExtentV * 1.1;
    const o = cp.origin;
    const u = cp.u;
    const v = cp.v;
    const corner = (su: number, sv: number) => [
      o[0] + su * hU * u[0] + sv * hV * v[0],
      o[1] + su * hU * u[1] + sv * hV * v[1],
      o[2] + su * hU * u[2] + sv * hV * v[2],
    ];
    const c00 = corner(-1, -1);
    const c10 = corner(+1, -1);
    const c11 = corner(+1, +1);
    const c01 = corner(-1, +1);
    const positions = new Float32Array([
      ...c00, ...c10, ...c11,
      ...c00, ...c11, ...c01,
    ]);
    const geo = new THREE.BufferGeometry();
    geo.setAttribute('position', new THREE.BufferAttribute(positions, 3));
    const mat = new THREE.MeshBasicMaterial({
      color: 0x4080ff,
      transparent: true,
      opacity: 0.25,
      side: THREE.DoubleSide,
      depthWrite: false,
    });
    cutPlaneGeo = geo;
    cutPlaneMat = mat;
    bumpCutPlaneRev();
    return () => {
      geo.dispose();
      mat.dispose();
    };
  });

  // Camera-direction bias for the overlay group: nudge it slightly toward
  // the camera so its surface always wins the depth test against the base
  // mesh, regardless of view angle. Bias size is scaled to scene extent
  // so it stays well below user-perceptible drift.
  $effect(() => {
    if (!overlayGroupRef) return;
    const dx = sharedCamera.posX - sharedCamera.targetX;
    const dy = sharedCamera.posY - sharedCamera.targetY;
    const dz = sharedCamera.posZ - sharedCamera.targetZ;
    const len = Math.sqrt(dx * dx + dy * dy + dz * dz);
    if (len < 1e-9) return;
    // Scene-scale-relative bias (~5e-5 of the camera-target distance).
    // Too small → z-fights with the base mesh; too big → drifts visibly
    // when zoomed in.
    const bias = len * 5e-5;
    overlayGroupRef.position.set(
      (dx / len) * bias,
      (dy / len) * bias,
      (dz / len) * bias,
    );
  });

  // Update color adjustment uniforms when props change.
  $effect(() => {
    colorUniforms.uBrightness.value = brightness / 100.0;
    colorUniforms.uContrast.value = (100.0 + contrast) / 100.0;
    colorUniforms.uSaturation.value = (100.0 + saturation) / 100.0;
  });

  // Recompute RBF weights and update warp uniforms when pins change.
  $effect(() => {
    solveAndUpdateWarpUniforms(warpPins);
  });

  // Track the last generation we applied so we don't re-apply our own updates.
  let appliedGen = 0;
  // Guards against re-entrant onchange during programmatic camera moves.
  let syncing = false;
  // Suppresses handleControlsChange during OrbitControls mount (separate from
  // syncing so the sync effect doesn't accidentally clear it).
  let mountSyncing = false;

  // Sync this viewer's camera to the shared camera state when it changes.
  $effect(() => {
    const gen = sharedCamera.generation;
    if (gen === appliedGen || !controlsRef || !scene) return;
    appliedGen = gen;

    syncing = true;
    controlsRef.object.position.set(sharedCamera.posX, sharedCamera.posY, sharedCamera.posZ);
    controlsRef.target.set(sharedCamera.targetX, sharedCamera.targetY, sharedCamera.targetZ);
    controlsRef.update();
    syncing = false;
  });

  // When the user interacts with this viewer, write to the shared camera.
  // Skip if position/target haven't actually changed (e.g. OrbitControls
  // firing onchange during mount with the same values we just set).
  const EPS = 1e-6;
  function handleControlsChange() {
    if (syncing || mountSyncing || !controlsRef) return;
    const pos = controlsRef.object.position;
    const tgt = controlsRef.target;
    if (Math.abs(pos.x - sharedCamera.posX) < EPS &&
        Math.abs(pos.y - sharedCamera.posY) < EPS &&
        Math.abs(pos.z - sharedCamera.posZ) < EPS &&
        Math.abs(tgt.x - sharedCamera.targetX) < EPS &&
        Math.abs(tgt.y - sharedCamera.targetY) < EPS &&
        Math.abs(tgt.z - sharedCamera.targetZ) < EPS) return;
    sharedCamera.posX = pos.x;
    sharedCamera.posY = pos.y;
    sharedCamera.posZ = pos.z;
    sharedCamera.targetX = tgt.x;
    sharedCamera.targetY = tgt.y;
    sharedCamera.targetZ = tgt.z;
    appliedGen = ++sharedCamera.generation;
  }
</script>

<div class="flex flex-col h-full">
  <div class="text-xs font-medium text-muted-foreground px-2 py-1">{label}</div>
  <div class="flex-1 rounded-md border bg-muted/30 overflow-hidden relative">
    {#if faceCount > 0}
      <div class="absolute top-2 left-2 z-10 bg-black/50 text-white text-xs px-2 py-1 rounded pointer-events-none">
        {formatSI(faceCount)} triangles
      </div>
    {/if}
    {#if scene && cameraSetup}
      <Canvas>
        <T.PerspectiveCamera
          makeDefault
          position={cameraSetup.position}
          up={[0, 0, 1]}
          fov={45}
          near={cameraSetup.near}
          far={cameraSetup.far}
        >
          <OrbitControls
            bind:ref={controlsRef}
            target={cameraSetup.target}
            enableDamping
            enabled={!pickMode && !pickTriangleMode && !stickerPlaceMode}
            onchange={handleControlsChange}
          />
          <!-- Lights + target parented to the camera so lighting is view-space
               (matches Orca's mm_gouraud shader). Intensities tuned for
               stronger shadows than the previous world-space setup. -->
          <!-- Target must stay a camera child: the lights' world-space
               direction is (target - light), and camera-parenting both keeps
               that vector rotating with the view. -->
          <T.Object3D bind:ref={lightTargetRef} />
          <T.DirectionalLight
            bind:ref={keyLightRef}
            position={[LIGHT_TOP_DIR[0] * LIGHT_POS_SCALE, LIGHT_TOP_DIR[1] * LIGHT_POS_SCALE, LIGHT_TOP_DIR[2] * LIGHT_POS_SCALE]}
            intensity={1.2}
          />
          <T.DirectionalLight
            bind:ref={fillLightRef}
            position={[LIGHT_FRONT_DIR[0] * LIGHT_POS_SCALE, LIGHT_FRONT_DIR[1] * LIGHT_POS_SCALE, LIGHT_FRONT_DIR[2] * LIGHT_POS_SCALE]}
            intensity={0.25}
          />
        </T.PerspectiveCamera>

        <!-- Ambient is direction-less, so it stays world-space. -->
        <T.AmbientLight intensity={0.2} />

        {#each scene.meshes as mesh, i}
          {#if viewMode === 'solid'}
            <T.Mesh geometry={mesh.geometry} material={mesh.material} />
          {:else}
            <T.Mesh geometry={mesh.geometry} material={viewSolidMat} />
            <!-- Pale pass: translucent real colors over the white base.
                 Opt out of raycasting so the picker keeps hitting the
                 white solid mesh deterministically (same reason as the
                 wireframe pass below). -->
            {#if paleMaterials[i]}
              <T.Mesh geometry={mesh.geometry} material={paleMaterials[i]} raycast={() => {}} />
            {/if}
            <!-- Wireframe pass shares the solid pass's geometry; opt it
                 out of raycasting so the triangle picker (and color
                 picker) hit the solid mesh deterministically rather
                 than relying on Three.js iteration order. -->
            <T.Mesh geometry={mesh.geometry} material={viewWireMat} raycast={() => {}} />
          {/if}
        {/each}

        <!-- Overlay is the alpha-wrap sticker carrier — translucent, designed
             to layer onto a colored base mesh. In hidden-line mode it would
             just add an opaque white shell with black lines that mask the
             base, so skip it entirely. -->
        {#if overlayScene && viewMode === 'solid'}
          <T.Group bind:ref={overlayGroupRef}>
            {#each overlayScene.meshes as mesh}
              <T.Mesh geometry={mesh.geometry} material={mesh.material} />
            {/each}
          </T.Group>
        {/if}

        {#if cutPlaneGeo && cutPlaneMat}
          <T.Mesh geometry={cutPlaneGeo} material={cutPlaneMat} renderOrder={999} />
        {/if}

        <Invalidator {brightness} {contrast} {saturation} extra={`${JSON.stringify(warpPins)}|cp${cutPlaneRev}|vm${viewMode}`} />
        {#if onCaptureReady}
          <SnapshotCapture onReady={onCaptureReady} />
        {/if}
        <AxesGizmo />
        <ColorPicker3D {pickMode} onPick={onColorPick} {brightness} {contrast} {saturation} />
        <TrianglePicker3D pickMode={pickTriangleMode} onPick={(h) => onTrianglePick?.({ viewerId, viewerLabel: label, ...h })} />
        <CellPicker3D pickMode={pickCellMode} onPick={(h) => onCellPick?.({ viewerId, viewerLabel: label, ...h })} />
        <StickerPlacer active={stickerPlaceMode} onPlace={onStickerPlace} {stickerImage} {stickerSize} {stickerRotation} />
      </Canvas>
    {:else if errorMessage}
      <div class="flex items-center justify-center h-full text-sm text-red-400 p-4 text-center">
        {errorMessage}
      </div>
    {:else if loading}
      <div class="flex items-center justify-center h-full text-sm text-muted-foreground gap-2">
        <LoaderCircleIcon class="w-4 h-4 animate-spin" />
        Loading {loading}
      </div>
    {:else if !((progressActive && stages.length > 0) || pipelineError)}
      <div class="flex items-center justify-center h-full text-sm text-muted-foreground">
        No model loaded
      </div>
    {/if}

    <!-- Pipeline progress overlay. Floats above the output mesh (or the
         empty panel) so stage status stays visible while the grey preview
         and, later, the coloured output render underneath. Bottom-left,
         with a translucent scrim for legibility over the model;
         pointer-events-none keeps the model orbitable through it. Hidden
         once the run finishes (progressActive=false) so the completed
         output shows unobstructed; errors keep it up. -->
    {#if (progressActive && stages.length > 0) || pipelineError}
      <div class="absolute inset-0 z-10 flex flex-col justify-end p-4 overflow-hidden pointer-events-none">
        <div class="flex flex-col gap-2 text-sm rounded-md bg-background/80 backdrop-blur-sm p-3 w-fit max-w-full">
          {#each stages as stage}
            <div class="flex items-center gap-2">
              {#if stage.status === 'done'}
                <CheckIcon class="w-4 h-4 text-green-500 shrink-0" />
              {:else if isStalled(stage, stageTick)}
                <LoaderCircleIcon class="w-4 h-4 animate-spin text-amber-500 shrink-0" />
              {:else}
                <LoaderCircleIcon class="w-4 h-4 animate-spin text-muted-foreground shrink-0" />
              {/if}
              <span class={stage.status === 'done' ? 'text-muted-foreground' : ''}>
                {stage.name}{#if stage.cached}<span class="text-xs ml-1 text-muted-foreground">(cache)</span>{/if}{#if isStalled(stage, stageTick)}<span class="text-amber-500 text-xs ml-1">(not responding)</span>{/if}
              </span>
              <span class="ml-auto text-xs text-muted-foreground tabular-nums">
                {#if stage.status === 'done' && stage.elapsed >= 0.1}
                  {stage.elapsed.toFixed(1)}s
                {:else if stage.status === 'running'}
                  {elapsedSince(stage.startedAt, stageTick)}s
                {/if}
              </span>
            </div>
            {#if stage.status === 'running' && stage.hasProgress && stage.total > 0}
              <div class="ml-6 h-2 bg-muted rounded-full overflow-hidden">
                <div class="h-full bg-primary rounded-full transition-all" style="width: {Math.round(100 * stage.current / stage.total)}%"></div>
              </div>
            {/if}
          {/each}
          {#if pipelineError}
            <div class="flex items-start gap-2 text-red-500">
              <span class="w-4 h-4 shrink-0 text-center font-bold leading-4">!</span>
              <span class="break-words">{pipelineError}</span>
            </div>
          {/if}
        </div>
      </div>
    {/if}
  </div>
</div>
