// colorFor maps text to a readable colour for the dark theme. The same text always gets the same
// colour. The hue comes from a hash of the text; lightness and chroma are fixed in OKLCH, a colour
// space whose lightness matches perceived brightness, so every hue reads equally well. HSV does not
// have this property: at the same value, yellow looks much brighter than blue. The result is then
// checked against the WCAG contrast ratio on the lightest panel background and lightened until it
// meets MIN_CONTRAST.

// The lightest background that coloured text sits on (the hover row colour).
export const COLOR_BACKGROUND = "#1f2731";
// WCAG AAA for normal text.
export const MIN_CONTRAST = 7;

const LIGHTNESS = 0.8;
const CHROMA = 0.13;

const cache = new Map<string, string>();

export function colorFor(text: string): string {
  let c = cache.get(text);
  if (!c) {
    c = pick(hueOf(text));
    cache.set(text, c);
  }
  return c;
}

// envCategory returns the part of an environment variable name before its first "_", or null when
// the name has no such prefix. Variables with the same prefix share a colour.
export function envCategory(name: string): string | null {
  const i = name.indexOf("_");
  return i > 0 ? name.slice(0, i) : null;
}

// hueOf hashes text with 32-bit FNV-1a and spreads the result over the colour wheel.
function hueOf(text: string): number {
  let h = 0x811c9dc5;
  for (let i = 0; i < text.length; i++) {
    h ^= text.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return ((h >>> 0) % 3600) / 10;
}

function pick(hue: number): string {
  const bg = luminance(hexToRgb(COLOR_BACKGROUND));
  for (let l = LIGHTNESS; l <= 1; l += 0.02) {
    // The check runs on the rounded hex value, which is what the page renders.
    const hex = rgbToHex(oklchToSrgb(l, CHROMA, hue));
    if (contrast(luminance(hexToRgb(hex)), bg) >= MIN_CONTRAST) return hex;
  }
  return "#ffffff";
}

// oklchToSrgb converts OKLCH to gamma-encoded sRGB in [0, 1]. A colour outside the sRGB gamut keeps
// its lightness and hue and loses chroma until it fits.
function oklchToSrgb(l: number, c: number, hueDeg: number): [number, number, number] {
  const h = (hueDeg * Math.PI) / 180;
  for (let chroma = c; ; chroma -= 0.005) {
    const lin = oklabToLinear(l, Math.max(0, chroma) * Math.cos(h), Math.max(0, chroma) * Math.sin(h));
    if (chroma <= 0 || lin.every((v) => v >= 0 && v <= 1)) return lin.map((v) => encode(Math.min(1, Math.max(0, v)))) as [number, number, number];
  }
}

function oklabToLinear(L: number, a: number, b: number): [number, number, number] {
  const l = (L + 0.3963377774 * a + 0.2158037573 * b) ** 3;
  const m = (L - 0.1055613458 * a - 0.0638541728 * b) ** 3;
  const s = (L - 0.0894841775 * a - 1.291485548 * b) ** 3;
  return [
    4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * s,
    -1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * s,
    -0.0041960863 * l - 0.7034186147 * m + 1.707614701 * s,
  ];
}

function encode(v: number): number {
  return v <= 0.0031308 ? 12.92 * v : 1.055 * v ** (1 / 2.4) - 0.055;
}

function decode(v: number): number {
  return v <= 0.04045 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4;
}

// luminance is the WCAG relative luminance of a gamma-encoded sRGB colour.
export function luminance([r, g, b]: [number, number, number]): number {
  return 0.2126 * decode(r) + 0.7152 * decode(g) + 0.0722 * decode(b);
}

export function contrast(a: number, b: number): number {
  return (Math.max(a, b) + 0.05) / (Math.min(a, b) + 0.05);
}

export function hexToRgb(hex: string): [number, number, number] {
  const n = parseInt(hex.slice(1), 16);
  return [((n >> 16) & 255) / 255, ((n >> 8) & 255) / 255, (n & 255) / 255];
}

function rgbToHex(rgb: [number, number, number]): string {
  return "#" + rgb.map((v) => Math.round(v * 255).toString(16).padStart(2, "0")).join("");
}
