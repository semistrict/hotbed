export interface AvatarGradientStop {
  readonly offset: string;
  readonly color: string;
  readonly opacity?: number;
}

export type AvatarShape = (
  | {
      readonly kind: "rect";
      readonly x: number;
      readonly y: number;
      readonly width: number;
      readonly height: number;
      readonly rx?: number;
      readonly fill?: string;
      readonly stroke?: string;
      readonly strokeWidth?: number;
      readonly opacity?: number;
    }
  | {
      readonly kind: "circle";
      readonly cx: number;
      readonly cy: number;
      readonly r: number;
      readonly fill?: string;
      readonly stroke?: string;
      readonly strokeWidth?: number;
      readonly opacity?: number;
    }
  | {
      readonly kind: "ellipse";
      readonly cx: number;
      readonly cy: number;
      readonly rx: number;
      readonly ry: number;
      readonly fill?: string;
      readonly stroke?: string;
      readonly strokeWidth?: number;
      readonly opacity?: number;
    }
  | {
      readonly kind: "path";
      readonly d: string;
      readonly fill?: string;
      readonly stroke?: string;
      readonly strokeWidth?: number;
      readonly strokeLinecap?: "round" | "square" | "butt";
      readonly strokeLinejoin?: "round" | "miter" | "bevel";
      readonly opacity?: number;
    }
  | {
      readonly kind: "polygon";
      readonly points: string;
      readonly fill?: string;
      readonly stroke?: string;
      readonly strokeWidth?: number;
      readonly opacity?: number;
    }
) & { readonly id?: string };

export type KeyedAvatarShape = AvatarShape & { readonly id: string };

export interface PersistentAgentAvatarSpec {
  readonly viewBox: "0 0 32 32";
  readonly bgStart: string;
  readonly bgEnd: string;
  readonly bgAngle: "diag" | "vert" | "horiz";
  readonly shapes: ReadonlyArray<KeyedAvatarShape>;
}

interface FunkyPalette {
  readonly bgStart: string;
  readonly bgEnd: string;
  readonly pattern: string;
  readonly body: string;
  readonly bodyShade: string;
  readonly accent: string;
  readonly ink: string;
  readonly eyeWhite: string;
  readonly cheek: string;
}

// High-contrast retro-pop & synth palettes tuned to pop cleanly at 16px-48px on dark and light surfaces.
const PALETTES: ReadonlyArray<FunkyPalette> = [
  {
    bgStart: "#2B1055",
    bgEnd: "#752092",
    pattern: "#FF6EC7",
    body: "#FFE66D",
    bodyShade: "#F4B942",
    accent: "#00F5D4",
    ink: "#1B102E",
    eyeWhite: "#FFFDF7",
    cheek: "#FF6B9D",
  },
  {
    bgStart: "#0B3954",
    bgEnd: "#087E8B",
    pattern: "#BFD7EA",
    body: "#FF5A5F",
    bodyShade: "#D63B40",
    accent: "#FFE66D",
    ink: "#091E2C",
    eyeWhite: "#FFFFFF",
    cheek: "#FF9F1C",
  },
  {
    bgStart: "#1A1423",
    bgEnd: "#3D314A",
    pattern: "#B5FF3B",
    body: "#6BF178",
    bodyShade: "#38C152",
    accent: "#FF4D8D",
    ink: "#12101A",
    eyeWhite: "#FAFFF5",
    cheek: "#FF70A6",
  },
  {
    bgStart: "#FF512F",
    bgEnd: "#DD2476",
    pattern: "#FFE066",
    body: "#4CE0D2",
    bodyShade: "#22B5A8",
    accent: "#FFF05A",
    ink: "#1C1026",
    eyeWhite: "#FFFFFF",
    cheek: "#FF85A1",
  },
  {
    bgStart: "#14213D",
    bgEnd: "#2B4C7E",
    pattern: "#FCA311",
    body: "#FF9F1C",
    bodyShade: "#E07A00",
    accent: "#72EFDD",
    ink: "#0D1526",
    eyeWhite: "#FFFDF5",
    cheek: "#FF595E",
  },
  {
    bgStart: "#240046",
    bgEnd: "#5A189A",
    pattern: "#C77DFF",
    body: "#FF70A6",
    bodyShade: "#E04882",
    accent: "#B8F2E6",
    ink: "#190033",
    eyeWhite: "#FFFFFF",
    cheek: "#FFD166",
  },
  {
    bgStart: "#064E3B",
    bgEnd: "#0F766E",
    pattern: "#A7F3D0",
    body: "#FDE047",
    bodyShade: "#EAB308",
    accent: "#F43F5E",
    ink: "#052E24",
    eyeWhite: "#FFFFFF",
    cheek: "#FB7185",
  },
  {
    bgStart: "#3B0764",
    bgEnd: "#9D174D",
    pattern: "#F9A8D4",
    body: "#38BDF8",
    bodyShade: "#0284C7",
    accent: "#FACC15",
    ink: "#1E0736",
    eyeWhite: "#F8FAFC",
    cheek: "#F472B6",
  },
  {
    bgStart: "#1E1B4B",
    bgEnd: "#4338CA",
    pattern: "#A5B4FC",
    body: "#FB923C",
    bodyShade: "#EA580C",
    accent: "#4ADE80",
    ink: "#131130",
    eyeWhite: "#FFFFFF",
    cheek: "#F43F5E",
  },
  {
    bgStart: "#0F172A",
    bgEnd: "#1E293B",
    pattern: "#38BDF8",
    body: "#E879F9",
    bodyShade: "#C026D3",
    accent: "#A3E635",
    ink: "#0B1120",
    eyeWhite: "#FFFFFF",
    cheek: "#FB7185",
  },
  {
    bgStart: "#7C2D12",
    bgEnd: "#C2410C",
    pattern: "#FDBA74",
    body: "#A3E635",
    bodyShade: "#65A30D",
    accent: "#38BDF8",
    ink: "#2A1205",
    eyeWhite: "#FFFBEB",
    cheek: "#FB7185",
  },
  {
    bgStart: "#134E4A",
    bgEnd: "#1D4ED8",
    pattern: "#93C5FD",
    body: "#F472B6",
    bodyShade: "#DB2777",
    accent: "#FDE047",
    ink: "#0F1D3A",
    eyeWhite: "#FFFFFF",
    cheek: "#FDBA74",
  },
];

function fnv1a(input: string): number {
  let hash = 0x811c9dc5;
  for (let i = 0; i < input.length; i++) {
    hash ^= input.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  return hash >>> 0;
}

function createRng(seed: string): () => number {
  let state = fnv1a(seed || "persistent-agent") || 0x9e3779b9;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let t = state;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function pick<T>(rng: () => number, items: ReadonlyArray<T>): T {
  return items[Math.floor(rng() * items.length) % items.length]!;
}

export function resolvePersistentAgentAvatarSeed(input: {
  readonly id?: string | number | null;
  readonly slug?: string | null;
  readonly t3codeThreadId?: string | null;
  readonly name?: string | null;
  readonly avatarSeed?: string | null;
  readonly persistentIdentity?: {
    readonly name: string;
    readonly avatarSeed?: string | undefined;
  } | null;
}): string {
  const explicit = (input.avatarSeed ?? input.persistentIdentity?.avatarSeed)?.trim();
  if (explicit) return explicit;
  const name = (input.name ?? input.persistentIdentity?.name)?.trim();
  const stableId =
    input.t3codeThreadId?.trim() ||
    (input.id !== undefined && input.id !== null ? String(input.id) : "") ||
    input.slug?.trim() ||
    "";
  if (name) return stableId ? `${name}:${stableId}` : name;
  return stableId || "persistent-agent";
}

function backgroundPatternShapes(style: number, color: string): ReadonlyArray<AvatarShape> {
  switch (style) {
    case 0:
      return [
        { kind: "circle", cx: 5, cy: 5, r: 1.5, fill: color, opacity: 0.28 },
        { kind: "circle", cx: 27, cy: 6, r: 1.2, fill: color, opacity: 0.25 },
        { kind: "circle", cx: 4, cy: 26, r: 1.8, fill: color, opacity: 0.22 },
        { kind: "circle", cx: 28, cy: 25, r: 1.4, fill: color, opacity: 0.28 },
      ];
    case 1:
      return [
        { kind: "path", d: "M-2 9 L9 -2", stroke: color, strokeWidth: 2, opacity: 0.2 },
        { kind: "path", d: "M22 34 L34 22", stroke: color, strokeWidth: 2, opacity: 0.2 },
        { kind: "path", d: "M-2 27 L14 11", stroke: color, strokeWidth: 1.5, opacity: 0.14 },
      ];
    case 2:
      return [
        {
          kind: "circle",
          cx: 16,
          cy: 17,
          r: 12.5,
          fill: "none",
          stroke: color,
          strokeWidth: 1.2,
          opacity: 0.22,
        },
        {
          kind: "circle",
          cx: 16,
          cy: 17,
          r: 15.5,
          fill: "none",
          stroke: color,
          strokeWidth: 0.9,
          opacity: 0.14,
        },
      ];
    case 3:
      return [
        { kind: "rect", x: 2, y: 2, width: 4, height: 4, rx: 0.8, fill: color, opacity: 0.2 },
        { kind: "rect", x: 6, y: 6, width: 4, height: 4, rx: 0.8, fill: color, opacity: 0.14 },
        { kind: "rect", x: 26, y: 22, width: 4, height: 4, rx: 0.8, fill: color, opacity: 0.2 },
        { kind: "rect", x: 22, y: 26, width: 4, height: 4, rx: 0.8, fill: color, opacity: 0.14 },
      ];
    default:
      return [
        { kind: "path", d: "M4 6 L5.5 4.5 L7 6 L5.5 7.5 Z", fill: color, opacity: 0.35 },
        { kind: "path", d: "M25 5 L26.2 3.8 L27.4 5 L26.2 6.2 Z", fill: color, opacity: 0.32 },
        { kind: "path", d: "M26 26 L27.5 24.5 L29 26 L27.5 27.5 Z", fill: color, opacity: 0.3 },
      ];
  }
}

function topperShapes(style: number, p: FunkyPalette): ReadonlyArray<AvatarShape> {
  switch (style) {
    case 0: // Antenna with glowing orb
      return [
        {
          kind: "path",
          d: "M16 9 L16 5.2",
          stroke: p.ink,
          strokeWidth: 1.8,
          strokeLinecap: "round",
        },
        { kind: "circle", cx: 16, cy: 4.2, r: 2.2, fill: p.accent, stroke: p.ink, strokeWidth: 1 },
        { kind: "circle", cx: 15.3, cy: 3.6, r: 0.6, fill: p.eyeWhite },
      ];
    case 1: // Twin bunny/bot antennae
      return [
        {
          kind: "path",
          d: "M12 10 L9.5 4.8",
          stroke: p.ink,
          strokeWidth: 1.7,
          strokeLinecap: "round",
        },
        {
          kind: "path",
          d: "M20 10 L22.5 4.8",
          stroke: p.ink,
          strokeWidth: 1.7,
          strokeLinecap: "round",
        },
        {
          kind: "circle",
          cx: 9.2,
          cy: 4.4,
          r: 1.7,
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
        {
          kind: "circle",
          cx: 22.8,
          cy: 4.4,
          r: 1.7,
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
      ];
    case 2: // Funky little crown
      return [
        {
          kind: "polygon",
          points: "10,10 11.2,4.6 14.2,7.2 16,3.8 17.8,7.2 20.8,4.6 22,10",
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 1,
        },
      ];
    case 3: // Sprout leaf
      return [
        {
          kind: "path",
          d: "M16 9.5 Q16 6 15.5 4.5",
          stroke: p.ink,
          strokeWidth: 1.5,
          strokeLinecap: "round",
          fill: "none",
        },
        {
          kind: "ellipse",
          cx: 13.2,
          cy: 5.2,
          rx: 2.4,
          ry: 1.3,
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
        {
          kind: "ellipse",
          cx: 18.6,
          cy: 5.8,
          rx: 2.1,
          ry: 1.1,
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
      ];
    case 4: // Floating halo
      return [
        {
          kind: "ellipse",
          cx: 16,
          cy: 4.6,
          rx: 5.5,
          ry: 1.6,
          fill: "none",
          stroke: p.accent,
          strokeWidth: 1.7,
        },
        {
          kind: "ellipse",
          cx: 16,
          cy: 4.6,
          rx: 5.5,
          ry: 1.6,
          fill: "none",
          stroke: p.eyeWhite,
          strokeWidth: 0.5,
          opacity: 0.7,
        },
      ];
    case 5: // Imp horns
      return [
        {
          kind: "path",
          d: "M10.5 10.5 Q7.2 6.5 9.2 3.8 Q11.5 5.5 13 9.2 Z",
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 1,
        },
        {
          kind: "path",
          d: "M21.5 10.5 Q24.8 6.5 22.8 3.8 Q20.5 5.5 19 9.2 Z",
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 1,
        },
      ];
    case 6: // Punk mohawk fins
      return [
        {
          kind: "polygon",
          points: "12.5,9.5 11.2,4.5 14.5,8.2",
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
        {
          kind: "polygon",
          points: "14.5,9.2 16,3.2 17.5,9.2",
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
        {
          kind: "polygon",
          points: "17.5,8.2 20.8,4.5 19.5,9.5",
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
      ];
    default: // None / clean dome
      return [];
  }
}

function bodyShapes(style: number, p: FunkyPalette): ReadonlyArray<AvatarShape> {
  switch (style) {
    case 0: // Chunky retro CRT monitor
      return [
        {
          kind: "rect",
          x: 5.5,
          y: 8.5,
          width: 21,
          height: 18,
          rx: 4,
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.4,
        },
        {
          kind: "rect",
          x: 7.5,
          y: 23,
          width: 17,
          height: 2.5,
          rx: 1,
          fill: p.bodyShade,
          opacity: 0.75,
        },
        {
          kind: "rect",
          x: 8,
          y: 10.5,
          width: 16,
          height: 12.2,
          rx: 2.2,
          fill: p.eyeWhite,
          opacity: 0.22,
        },
      ];
    case 1: // Plump squish blob
      return [
        {
          kind: "path",
          d: "M7 22 C6 14 9.5 8.5 16 8.5 C22.5 8.5 26 14 25 22 C24.3 26.5 21 27.5 16 27.5 C11 27.5 7.7 26.5 7 22 Z",
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.4,
        },
        {
          kind: "path",
          d: "M9.5 23.8 Q16 26.8 22.5 23.8",
          fill: "none",
          stroke: p.bodyShade,
          strokeWidth: 2,
          strokeLinecap: "round",
          opacity: 0.65,
        },
      ];
    case 2: // Cat-eared cyber bot
      return [
        {
          kind: "polygon",
          points: "7.2,13.5 6.8,6.2 13,9.6",
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.3,
        },
        {
          kind: "polygon",
          points: "24.8,13.5 25.2,6.2 19,9.6",
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.3,
        },
        { kind: "polygon", points: "8.4,11.6 8.3,8 11.4,9.8", fill: p.accent },
        { kind: "polygon", points: "23.6,11.6 23.7,8 20.6,9.8", fill: p.accent },
        {
          kind: "rect",
          x: 6.5,
          y: 9.2,
          width: 19,
          height: 17.3,
          rx: 6.5,
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.4,
        },
      ];
    case 3: // Chamfered mecha helm + earpods
      return [
        {
          kind: "rect",
          x: 3.5,
          y: 14,
          width: 3.5,
          height: 6.5,
          rx: 1.5,
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 1.1,
        },
        {
          kind: "rect",
          x: 25,
          y: 14,
          width: 3.5,
          height: 6.5,
          rx: 1.5,
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 1.1,
        },
        {
          kind: "polygon",
          points: "10,8.5 22,8.5 25.5,12.5 25.5,23 21.5,26.8 10.5,26.8 6.5,23 6.5,12.5",
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.4,
        },
        {
          kind: "rect",
          x: 11,
          y: 9.8,
          width: 10,
          height: 1.6,
          rx: 0.8,
          fill: p.bodyShade,
          opacity: 0.7,
        },
      ];
    case 4: // Arcade ghost phantom
      return [
        {
          kind: "path",
          d: "M7 26.5 L7 16.5 C7 11.2 10.8 8.2 16 8.2 C21.2 8.2 25 11.2 25 16.5 L25 26.5 L22 24.2 L19 26.5 L16 24.2 L13 26.5 L10 24.2 Z",
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.4,
          strokeLinejoin: "round",
        },
      ];
    case 5: // Capsule pill droid
      return [
        {
          kind: "rect",
          x: 7.5,
          y: 7.5,
          width: 17,
          height: 20,
          rx: 8.5,
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.4,
        },
        {
          kind: "path",
          d: "M8.5 22.8 L23.5 22.8",
          stroke: p.accent,
          strokeWidth: 2,
          opacity: 0.85,
        },
      ];
    case 6: // Mushroom sprite
      return [
        {
          kind: "rect",
          x: 9.2,
          y: 14,
          width: 13.6,
          height: 12.8,
          rx: 4.5,
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.4,
        },
        {
          kind: "path",
          d: "M4.8 15.8 C4.8 9.8 9.8 6.8 16 6.8 C22.2 6.8 27.2 9.8 27.2 15.8 C27.2 16.8 25.5 17 16 17 C6.5 17 4.8 16.8 4.8 15.8 Z",
          fill: p.accent,
          stroke: p.ink,
          strokeWidth: 1.3,
        },
        { kind: "circle", cx: 11.2, cy: 11.5, r: 1.8, fill: p.eyeWhite, opacity: 0.9 },
        { kind: "circle", cx: 20.4, cy: 11.2, r: 1.5, fill: p.eyeWhite, opacity: 0.9 },
        { kind: "circle", cx: 16, cy: 9.2, r: 1.2, fill: p.eyeWhite, opacity: 0.85 },
      ];
    default: // Faceted crystal golem
      return [
        {
          kind: "polygon",
          points: "16,7 25.5,14.5 22.8,26.5 9.2,26.5 6.5,14.5",
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 1.4,
        },
        { kind: "polygon", points: "16,7 25.5,14.5 16,13.5", fill: p.eyeWhite, opacity: 0.25 },
        {
          kind: "polygon",
          points: "16,13.5 25.5,14.5 22.8,26.5",
          fill: p.bodyShade,
          opacity: 0.35,
        },
      ];
  }
}

function eyeShapes(style: number, p: FunkyPalette, yOffset: number): ReadonlyArray<AvatarShape> {
  const y = 16.5 + yOffset;
  switch (style) {
    case 0: // Glowing cyber visor
      return [
        { kind: "rect", x: 8.5, y: y - 2.2, width: 15, height: 4.8, rx: 2.4, fill: p.ink },
        { kind: "rect", x: 9.8, y: y - 1.1, width: 12.4, height: 2.5, rx: 1.2, fill: p.accent },
        {
          kind: "path",
          d: `M11 ${y - 0.8} L13.5 ${y - 0.8}`,
          stroke: p.eyeWhite,
          strokeWidth: 1,
          strokeLinecap: "round",
        },
      ];
    case 1: // Asymmetric expressive googly eyes
      return [
        {
          kind: "circle",
          cx: 12.2,
          cy: y,
          r: 2.9,
          fill: p.eyeWhite,
          stroke: p.ink,
          strokeWidth: 1.1,
        },
        {
          kind: "circle",
          cx: 19.9,
          cy: y + 0.3,
          r: 2.3,
          fill: p.eyeWhite,
          stroke: p.ink,
          strokeWidth: 1.1,
        },
        { kind: "circle", cx: 12.8, cy: y, r: 1.3, fill: p.ink },
        { kind: "circle", cx: 19.5, cy: y + 0.3, r: 1.1, fill: p.ink },
        { kind: "circle", cx: 11.7, cy: y - 0.9, r: 0.55, fill: p.eyeWhite },
        { kind: "circle", cx: 19.1, cy: y - 0.4, r: 0.45, fill: p.eyeWhite },
      ];
    case 2: // Playful wink
      return [
        {
          kind: "circle",
          cx: 12.2,
          cy: y,
          r: 2.5,
          fill: p.eyeWhite,
          stroke: p.ink,
          strokeWidth: 1.1,
        },
        { kind: "circle", cx: 12.5, cy: y, r: 1.2, fill: p.ink },
        { kind: "circle", cx: 11.8, cy: y - 0.7, r: 0.5, fill: p.eyeWhite },
        {
          kind: "path",
          d: `M17.5 ${y + 0.4} Q19.8 ${y - 1.9} 22 ${y + 0.4}`,
          fill: "none",
          stroke: p.ink,
          strokeWidth: 1.8,
          strokeLinecap: "round",
        },
      ];
    case 3: // Funky retro shades
      return [
        { kind: "rect", x: 8.4, y: y - 2, width: 6.8, height: 4.4, rx: 1.2, fill: p.ink },
        { kind: "rect", x: 16.8, y: y - 2, width: 6.8, height: 4.4, rx: 1.2, fill: p.ink },
        { kind: "path", d: `M15.2 ${y - 0.5} L16.8 ${y - 0.5}`, stroke: p.ink, strokeWidth: 1.5 },
        {
          kind: "path",
          d: `M9.8 ${y - 0.9} L11.5 ${y + 0.9}`,
          stroke: p.accent,
          strokeWidth: 1.2,
          strokeLinecap: "round",
        },
        {
          kind: "path",
          d: `M18.2 ${y - 0.9} L19.9 ${y + 0.9}`,
          stroke: p.accent,
          strokeWidth: 1.2,
          strokeLinecap: "round",
        },
      ];
    case 4: // Giant cyclops lens
      return [
        {
          kind: "circle",
          cx: 16,
          cy: y - 0.2,
          r: 4.2,
          fill: p.eyeWhite,
          stroke: p.ink,
          strokeWidth: 1.3,
        },
        { kind: "circle", cx: 16, cy: y - 0.2, r: 2.3, fill: p.accent },
        { kind: "circle", cx: 16, cy: y - 0.2, r: 1.2, fill: p.ink },
        { kind: "circle", cx: 14.8, cy: y - 1.4, r: 0.8, fill: p.eyeWhite },
      ];
    case 5: // Starry pixel eyes
      return [
        {
          kind: "path",
          d: `M10.5 ${y - 1.5} L13.8 ${y + 1.5} M13.8 ${y - 1.5} L10.5 ${y + 1.5}`,
          stroke: p.ink,
          strokeWidth: 1.6,
          strokeLinecap: "round",
        },
        {
          kind: "path",
          d: `M18.2 ${y - 1.5} L21.5 ${y + 1.5} M21.5 ${y - 1.5} L18.2 ${y + 1.5}`,
          stroke: p.ink,
          strokeWidth: 1.6,
          strokeLinecap: "round",
        },
      ];
    case 6: // Chill half-lidded eyes
      return [
        {
          kind: "circle",
          cx: 12.2,
          cy: y + 0.2,
          r: 2.3,
          fill: p.eyeWhite,
          stroke: p.ink,
          strokeWidth: 1.1,
        },
        {
          kind: "circle",
          cx: 19.8,
          cy: y + 0.2,
          r: 2.3,
          fill: p.eyeWhite,
          stroke: p.ink,
          strokeWidth: 1.1,
        },
        { kind: "circle", cx: 12.2, cy: y + 0.6, r: 1.1, fill: p.ink },
        { kind: "circle", cx: 19.8, cy: y + 0.6, r: 1.1, fill: p.ink },
        {
          kind: "rect",
          x: 9.6,
          y: y - 2.3,
          width: 5.2,
          height: 2.2,
          rx: 0.7,
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
        {
          kind: "rect",
          x: 17.2,
          y: y - 2.3,
          width: 5.2,
          height: 2.2,
          rx: 0.7,
          fill: p.body,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
      ];
    default: // Triple alien eyes
      return [
        {
          kind: "circle",
          cx: 11.2,
          cy: y + 0.4,
          r: 1.9,
          fill: p.eyeWhite,
          stroke: p.ink,
          strokeWidth: 1,
        },
        {
          kind: "circle",
          cx: 16,
          cy: y - 1.2,
          r: 2.1,
          fill: p.eyeWhite,
          stroke: p.ink,
          strokeWidth: 1,
        },
        {
          kind: "circle",
          cx: 20.8,
          cy: y + 0.4,
          r: 1.9,
          fill: p.eyeWhite,
          stroke: p.ink,
          strokeWidth: 1,
        },
        { kind: "circle", cx: 11.2, cy: y + 0.4, r: 0.9, fill: p.ink },
        { kind: "circle", cx: 16, cy: y - 1.2, r: 1, fill: p.ink },
        { kind: "circle", cx: 20.8, cy: y + 0.4, r: 0.9, fill: p.ink },
      ];
  }
}

function mouthShapes(style: number, p: FunkyPalette, yOffset: number): ReadonlyArray<AvatarShape> {
  const y = 21.8 + yOffset;
  switch (style) {
    case 0: // Cheerful grin
      return [
        {
          kind: "path",
          d: `M12.2 ${y - 0.6} Q16 ${y + 2.4} 19.8 ${y - 0.6}`,
          fill: "none",
          stroke: p.ink,
          strokeWidth: 1.6,
          strokeLinecap: "round",
        },
      ];
    case 1: // Cheeky blep tongue
      return [
        {
          kind: "path",
          d: `M12.5 ${y - 0.4} Q16 ${y + 1.6} 19.5 ${y - 0.4}`,
          fill: "none",
          stroke: p.ink,
          strokeWidth: 1.5,
          strokeLinecap: "round",
        },
        {
          kind: "path",
          d: `M14.8 ${y + 0.4} Q16 ${y + 3.2} 17.5 ${y + 0.4} Z`,
          fill: p.cheek,
          stroke: p.ink,
          strokeWidth: 0.9,
        },
      ];
    case 2: // Zig-zag grin
      return [
        {
          kind: "path",
          d: `M11.6 ${y} L13.4 ${y + 1.3} L15.1 ${y - 0.4} L16.9 ${y + 1.3} L18.6 ${y - 0.4} L20.4 ${y}`,
          fill: "none",
          stroke: p.ink,
          strokeWidth: 1.4,
          strokeLinecap: "round",
          strokeLinejoin: "round",
        },
      ];
    case 3: // Cat :3 mouth
      return [
        {
          kind: "path",
          d: `M12.5 ${y} Q14.2 ${y + 1.8} 16 ${y} Q17.8 ${y + 1.8} 19.5 ${y}`,
          fill: "none",
          stroke: p.ink,
          strokeWidth: 1.5,
          strokeLinecap: "round",
        },
      ];
    case 4: // Audio equalizer bar mouth
      return [
        { kind: "rect", x: 11.4, y: y - 1, width: 9.2, height: 2.6, rx: 1.1, fill: p.ink },
        { kind: "rect", x: 12.6, y: y - 0.3, width: 1.4, height: 1.2, rx: 0.3, fill: p.accent },
        { kind: "rect", x: 15.3, y: y - 0.5, width: 1.4, height: 1.6, rx: 0.3, fill: p.accent },
        { kind: "rect", x: 18, y: y - 0.3, width: 1.4, height: 1.2, rx: 0.3, fill: p.accent },
      ];
    case 5: // Smug side smirk
      return [
        {
          kind: "path",
          d: `M13.2 ${y + 0.5} Q16.8 ${y + 1.2} 19.6 ${y - 1}`,
          fill: "none",
          stroke: p.ink,
          strokeWidth: 1.6,
          strokeLinecap: "round",
        },
      ];
    default: // Surprised little o
      return [
        { kind: "ellipse", cx: 16, cy: y + 0.2, rx: 1.6, ry: 1.9, fill: p.ink },
        { kind: "ellipse", cx: 16, cy: y + 0.6, rx: 0.8, ry: 0.7, fill: p.cheek },
      ];
  }
}

export function buildPersistentAgentAvatar(seed: string): PersistentAgentAvatarSpec {
  const rng = createRng(seed);
  const palette = pick(rng, PALETTES);
  const bgAngle = pick(rng, ["diag", "vert", "horiz"] as const);
  const patternStyle = Math.floor(rng() * 5);
  const bodyStyle = Math.floor(rng() * 8);
  // Mushroom cap already fills the top, so skip extra toppers on it.
  const topperStyle = bodyStyle === 6 ? 7 : Math.floor(rng() * 8);
  const eyeStyle = Math.floor(rng() * 8);
  const mouthStyle = Math.floor(rng() * 7);
  const hasBlush = rng() > 0.35;
  const yOffset = bodyStyle === 6 ? 2.2 : 0;

  const shapes: AvatarShape[] = [
    ...backgroundPatternShapes(patternStyle, palette.pattern),
    ...topperShapes(topperStyle, palette),
    ...bodyShapes(bodyStyle, palette),
    ...eyeShapes(eyeStyle, palette, yOffset),
    ...(hasBlush
      ? ([
          {
            kind: "ellipse",
            cx: 9.8,
            cy: 20 + yOffset,
            rx: 1.5,
            ry: 0.9,
            fill: palette.cheek,
            opacity: 0.55,
          },
          {
            kind: "ellipse",
            cx: 22.2,
            cy: 20 + yOffset,
            rx: 1.5,
            ry: 0.9,
            fill: palette.cheek,
            opacity: 0.55,
          },
        ] satisfies ReadonlyArray<AvatarShape>)
      : []),
    ...mouthShapes(mouthStyle, palette, yOffset),
  ];

  return {
    viewBox: "0 0 32 32",
    bgStart: palette.bgStart,
    bgEnd: palette.bgEnd,
    bgAngle,
    shapes: shapes.map((shape, index) => ({ ...shape, id: `${shape.kind}-${index}` })),
  };
}
