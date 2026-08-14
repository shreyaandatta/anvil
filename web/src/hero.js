/**
 * Scroll-driven WebGL hero: scattered points settle into the levels of an LSM
 * tree as you scroll.
 *
 * Same technique as the scroll story it replaces — every particle carries two
 * positions, a scattered one and a formed one, and the vertex shader mixes
 * between them by a scroll-driven uniform. One draw call, no image assets, so
 * it renders at the display's native resolution instead of decoding frames.
 *
 * What changed is the formation, and it is not decoration. The points settle
 * into horizontal bands: a small hot one at the top for the memtable, then each
 * level below wider, colder and more numerous, which is the actual shape of the
 * thing this page is about. Colour runs amber at the top to steel at the
 * bottom, because in an LSM tree the data really does get colder as it sinks.
 *
 * Degrades in two steps: `prefers-reduced-motion` renders one static formed
 * frame, and a machine without WebGL gets a CSS gradient and no canvas at all.
 */

import * as THREE from 'three';

const LEVELS = [
  // count, y, halfWidth, halfDepth, colour
  { n: 1200, y: 3.2, w: 1.1, d: 0.5, color: [1.0, 0.62, 0.24] }, // memtable
  { n: 3000, y: 1.6, w: 2.2, d: 0.9, color: [0.98, 0.45, 0.2] },
  { n: 7000, y: 0.0, w: 3.8, d: 1.4, color: [0.75, 0.42, 0.36] },
  { n: 14000, y: -1.7, w: 6.0, d: 2.0, color: [0.45, 0.45, 0.55] },
  { n: 26000, y: -3.5, w: 9.0, d: 2.8, color: [0.29, 0.38, 0.52] },
];

// Progress is 0..1 across the *whole* page, so the formation has to finish
// early — it is the opening beat, not the entire story. The camera then keeps
// descending through the levels for the rest of the scroll.
const FORM_START = 0.02;
const FORM_END = 0.2;

// Once formed, the field dims so the chapter copy is readable over it. At full
// brightness the text sits on top of 51k additive points and cannot be read.
const DIM_START = 0.22;
const DIM_END = 0.34;
const DIM_FLOOR = 0.28;

const EASE = 0.18;

const smoothstep = (a, b, x) => {
  const t = Math.max(0, Math.min(1, (x - a) / (b - a)));
  return t * t * (3 - 2 * t);
};

function mulberry32(seed) {
  return function rand() {
    seed |= 0;
    seed = (seed + 0x6d2b79f5) | 0;
    let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function buildAttributes() {
  const total = LEVELS.reduce((a, l) => a + l.n, 0);
  const formed = new Float32Array(total * 3);
  const chaos = new Float32Array(total * 3);
  const color = new Float32Array(total * 3);
  const size = new Float32Array(total);
  const delay = new Float32Array(total);

  const rand = mulberry32(0xa5f17);
  let i = 0;

  LEVELS.forEach((level, li) => {
    for (let k = 0; k < level.n; k++, i++) {
      // Formed: a flat slab, denser toward its middle so the band reads as a
      // solid run of sorted keys rather than a cloud.
      const bias = (rand() + rand() + rand()) / 3; // ~normal, centred
      formed[i * 3] = (bias * 2 - 1) * level.w;
      formed[i * 3 + 1] = level.y + (rand() - 0.5) * 0.16;
      formed[i * 3 + 2] = (rand() - 0.5) * 2 * level.d;

      // Chaos: an unsorted shell the points fall in from.
      const theta = rand() * Math.PI * 2;
      const phi = Math.acos(2 * rand() - 1);
      const r = 9 + rand() * 13;
      chaos[i * 3] = r * Math.sin(phi) * Math.cos(theta);
      chaos[i * 3 + 1] = r * Math.cos(phi) * 0.75;
      chaos[i * 3 + 2] = r * Math.sin(phi) * Math.sin(theta);

      const shade = 0.82 + rand() * 0.35;
      color[i * 3] = level.color[0] * shade;
      color[i * 3 + 1] = level.color[1] * shade;
      color[i * 3 + 2] = level.color[2] * shade;

      size[i] = (li === 0 ? 2.6 : 1.7) + rand() * 1.5;

      // Upper levels land first: the memtable fills before anything is flushed
      // beneath it.
      delay[i] = (li / LEVELS.length) * 0.45 + rand() * 0.2;
    }
  });

  return { total, formed, chaos, color, size, delay };
}

const VERT = /* glsl */ `
  attribute vec3 chaosPos;
  attribute vec3 tint;
  attribute float pSize;
  attribute float pDelay;

  uniform float uForm;
  uniform float uTime;
  uniform float uPixelRatio;

  varying vec3 vTint;
  varying float vGlow;

  void main() {
    // Each point starts settling at its own delay, so the levels land top-down
    // rather than the whole field snapping into place at once.
    float t = clamp((uForm - pDelay) / 0.55, 0.0, 1.0);
    t = t * t * (3.0 - 2.0 * t); // smoothstep

    vec3 pos = mix(chaosPos, position, t);

    // A little drift that dies out as the point settles — scattered data is
    // restless, sorted data is not.
    float drift = (1.0 - t) * 0.35;
    pos.x += sin(uTime * 0.6 + pDelay * 30.0) * drift;
    pos.y += cos(uTime * 0.5 + pDelay * 22.0) * drift;

    vTint = tint;
    vGlow = t;

    vec4 mv = modelViewMatrix * vec4(pos, 1.0);
    gl_PointSize = pSize * uPixelRatio * (14.0 / -mv.z);
    gl_Position = projectionMatrix * mv;
  }
`;

const FRAG = /* glsl */ `
  varying vec3 vTint;
  varying float vGlow;

  uniform float uDim;

  void main() {
    vec2 c = gl_PointCoord - vec2(0.5);
    float d = dot(c, c);
    if (d > 0.25) discard;

    float falloff = 1.0 - smoothstep(0.0, 0.25, d);
    // Settled points burn a little brighter — the formation is the payoff, so
    // it should visibly arrive.
    vec3 col = vTint * (0.55 + vGlow * 0.75);
    gl_FragColor = vec4(col, falloff * (0.35 + vGlow * 0.65) * uDim);
  }
`;

export class Hero {
  constructor(mount) {
    this.mount = mount;
    this.progress = 0;
    this.target = 0;
    this.disposed = false;

    this.reduced = window.matchMedia('(prefers-reduced-motion: reduce)').matches;

    try {
      this.renderer = new THREE.WebGLRenderer({ antialias: false, alpha: true });
    } catch {
      mount.classList.add('hero-fallback');
      return;
    }
    if (!this.renderer.getContext()) {
      mount.classList.add('hero-fallback');
      return;
    }

    this.pixelRatio = Math.min(window.devicePixelRatio || 1, 1.75);
    this.renderer.setPixelRatio(this.pixelRatio);
    this.renderer.setClearColor(0x000000, 0);
    mount.appendChild(this.renderer.domElement);

    this.scene = new THREE.Scene();
    this.camera = new THREE.PerspectiveCamera(52, 1, 0.1, 200);

    const a = buildAttributes();
    this.count = a.total;

    const geo = new THREE.BufferGeometry();
    geo.setAttribute('position', new THREE.BufferAttribute(a.formed, 3));
    geo.setAttribute('chaosPos', new THREE.BufferAttribute(a.chaos, 3));
    geo.setAttribute('tint', new THREE.BufferAttribute(a.color, 3));
    geo.setAttribute('pSize', new THREE.BufferAttribute(a.size, 1));
    geo.setAttribute('pDelay', new THREE.BufferAttribute(a.delay, 1));
    // The chaos shell reaches further than the formed slabs, so bound by it or
    // the whole field gets frustum-culled the moment it scatters.
    geo.boundingSphere = new THREE.Sphere(new THREE.Vector3(0, 0, 0), 26);

    this.uniforms = {
      uForm: { value: 0 },
      uTime: { value: 0 },
      uDim: { value: 1 },
      uPixelRatio: { value: this.pixelRatio },
    };

    this.points = new THREE.Points(
      geo,
      new THREE.ShaderMaterial({
        uniforms: this.uniforms,
        vertexShader: VERT,
        fragmentShader: FRAG,
        transparent: true,
        depthWrite: false,
        blending: THREE.AdditiveBlending,
      })
    );
    this.scene.add(this.points);

    this.onResize = this.onResize.bind(this);
    window.addEventListener('resize', this.onResize);
    this.onResize();

    if (this.reduced) {
      // One static frame of the formed tree, from partway down the descent and
      // already dimmed — nothing will scroll to dim it later, and the chapter
      // copy sits over this frame for the whole page.
      this.uniforms.uForm.value = 1;
      this.uniforms.uDim.value = DIM_FLOOR;
      this.placeCamera(0.45);
      this.renderer.render(this.scene, this.camera);
      return;
    }

    this.clock = new THREE.Clock();
    this.tick = this.tick.bind(this);
    this.raf = requestAnimationFrame(this.tick);
  }

  /** Scroll progress, 0..1, from the page. */
  setProgress(p) {
    this.target = Math.max(0, Math.min(1, p));
  }

  placeCamera(p) {
    // Start high and wide over the scatter, then sink past every level in turn
    // — memtable at y=3.2 down to the deepest at y=-3.5 — so the descent lasts
    // the whole page instead of finishing in the first two screens. Reading the
    // page and sinking through the tree are the same motion.
    const y = 8.0 - p * 12.5;
    const z = 18.0 - p * 9.0;
    this.camera.position.set(Math.sin(p * 2.2) * 3.0, y, z);
    this.camera.lookAt(0, 3.2 - p * 7.2, 0);
  }

  /** Field brightness: full while forming, then down so copy stays readable. */
  dimFor(p) {
    return 1 - (1 - DIM_FLOOR) * smoothstep(DIM_START, DIM_END, p);
  }

  onResize() {
    if (!this.renderer) return;
    const w = this.mount.clientWidth || window.innerWidth;
    const h = this.mount.clientHeight || window.innerHeight;
    this.renderer.setSize(w, h, false);
    this.camera.aspect = w / h;
    this.camera.updateProjectionMatrix();
  }

  tick() {
    if (this.disposed) return;
    this.raf = requestAnimationFrame(this.tick);

    this.progress += (this.target - this.progress) * EASE;

    const span = FORM_END - FORM_START;
    const form = Math.max(0, Math.min(1, (this.progress - FORM_START) / span));

    this.uniforms.uForm.value = form;
    this.uniforms.uTime.value = this.clock.getElapsedTime();
    this.uniforms.uDim.value = this.dimFor(this.progress);
    this.placeCamera(this.progress);

    this.renderer.render(this.scene, this.camera);
  }

  dispose() {
    this.disposed = true;
    if (this.raf) cancelAnimationFrame(this.raf);
    window.removeEventListener('resize', this.onResize);
    if (this.renderer) {
      this.points.geometry.dispose();
      this.points.material.dispose();
      this.renderer.dispose();
    }
  }
}
