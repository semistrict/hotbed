import { memo, useCallback, useMemo, useState } from "react";
import type { FoldedStack, ProfileFrame } from "../api";
import { frameLabel } from "../api/folded";

export interface FlameNode {
  name: string;
  frameType: string;
  total: number;
  self: number;
  depth: number;
  children: Map<string, FlameNode>;
}

interface PositionedFrame {
  key: string;
  path: string[];
  name: string;
  lowerName: string;
  frameType: string;
  baseFill: string;
  total: number;
  self: number;
  depth: number;
  xPct: number;
  wPct: number;
}

const EMPTY_PATH: string[] = [];

export function buildTree(stacks: FoldedStack[], frames: readonly ProfileFrame[]): FlameNode {
  const root: FlameNode = { name: "all", frameType: "root", total: 0, self: 0, depth: 0, children: new Map() };
  const labels = frames.map(frameLabel);
  for (const st of stacks) {
    const samples = Number(st.samples);
    if (st.frames.length === 0 || samples <= 0) continue;
    root.total += samples;
    let cur = root;
    for (let i = 0; i < st.frames.length; i++) {
      const idx = st.frames[i]!;
      const frame = frames[idx];
      if (!frame) continue;
      const isLeaf = i === st.frames.length - 1;
      const name = labels[idx]!;
      let child = cur.children.get(name);
      if (!child) {
        child = { name, frameType: frame.frameType || "native", total: 0, self: 0, depth: i + 1, children: new Map() };
        cur.children.set(name, child);
      }
      child.total += samples;
      if (isLeaf) child.self += samples;
      cur = child;
    }
  }
  return root;
}

/** Resolve a root-to-node frame path against the current tree; returns null if missing or empty. */
export function findNodeByPath(root: FlameNode, path: readonly string[] | null): FlameNode | null {
  if (!path || path.length === 0) return null;
  let cur = root;
  for (const seg of path) {
    const next = cur.children.get(seg);
    if (!next) return null;
    cur = next;
  }
  return cur.total > 0 ? cur : null;
}

function hashHue(name: string): number {
  let h = 2166136261;
  for (let i = 0; i < name.length; i++) {
    h ^= name.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return Math.abs(h) % 100;
}

function baseFrameFill(name: string, frameType: string): string {
  if (frameType === "root") return "var(--muted)";
  const v = hashHue(name);
  if (frameType === "kernel") {
    return `color-mix(in oklab, var(--frost) ${42 + (v % 34)}%, var(--card))`;
  }
  if (frameType === "go" || frameType === "python" || frameType === "v8" || frameType === "ruby" || frameType === "hotspot") {
    return `color-mix(in oklab, var(--series-3) ${38 + (v % 34)}%, var(--card))`;
  }
  return `color-mix(in oklab, var(--primary) ${36 + (v % 36)}%, var(--card))`;
}

function layoutFrom(
  root: FlameNode,
  totalRef: number,
  basePath: readonly string[],
): { frames: PositionedFrame[]; maxDepth: number; byKey: Map<string, PositionedFrame> } {
  const frames: PositionedFrame[] = [];
  const byKey = new Map<string, PositionedFrame>();
  let maxDepth = 0;

  const walk = (node: FlameNode, xPct: number, wPct: number, relDepth: number, path: string[]) => {
    if (wPct < 0.25) return; // skip sub-pixel slivers
    maxDepth = Math.max(maxDepth, relDepth);
    const key = path.length === 0 ? "\0root" : path.join("\0");
    const positioned: PositionedFrame = {
      key,
      path,
      name: node.name,
      lowerName: node.name.toLowerCase(),
      frameType: node.frameType,
      baseFill: baseFrameFill(node.name, node.frameType),
      total: node.total,
      self: node.self,
      depth: relDepth,
      xPct,
      wPct,
    };
    frames.push(positioned);
    byKey.set(key, positioned);
    const sorted = Array.from(node.children.values()).sort((a, b) => b.total - a.total || a.name.localeCompare(b.name));
    let cursor = xPct;
    for (const child of sorted) {
      const cw = totalRef > 0 ? (child.total / totalRef) * 100 : 0;
      if (cw >= 0.25) {
        walk(child, cursor, cw, relDepth + 1, [...path, child.name]);
      }
      cursor += cw;
    }
  };

  walk(root, 0, 100, 0, [...basePath]);
  return { frames, maxDepth, byKey };
}

const ROW_H = 22;

const FlamePlot = memo(function FlamePlot({
  frames,
  totalH,
  treeTotal,
  query,
  amount,
  onZoom,
  onHoverEnter,
  onHoverLeave,
}: {
  frames: readonly PositionedFrame[];
  totalH: number;
  treeTotal: number;
  query: string;
  amount: (samples: number) => string;
  onZoom: (path: string[]) => void;
  onHoverEnter: (key: string) => void;
  onHoverLeave: (key: string) => void;
}) {
  return (
    <div className="max-h-[480px] overflow-auto rounded-lg border border-border bg-background/60 p-2">
      <div className="relative w-full min-w-[520px]" style={{ height: `${totalH}px` }}>
        {frames.map((fr) => {
          // Flamegraph grows upward from root at bottom.
          const bottom = fr.depth * (ROW_H + 2);
          const pctOfAll = treeTotal > 0 ? (100 * fr.total) / treeTotal : 0;
          const matched = query !== "" && fr.lowerName.includes(query);
          return (
            <button
              key={fr.key}
              type="button"
              onClick={() => onZoom(fr.path)}
              onMouseEnter={() => onHoverEnter(fr.key)}
              onMouseLeave={() => onHoverLeave(fr.key)}
              onFocus={() => onHoverEnter(fr.key)}
              onBlur={() => onHoverLeave(fr.key)}
              title={`${fr.name} (${amount(fr.total)}, ${pctOfAll.toFixed(1)}%)`}
              style={{
                left: `${fr.xPct}%`,
                width: `calc(${fr.wPct}% - 1px)`,
                bottom: `${bottom}px`,
                height: `${ROW_H}px`,
                background: matched ? "var(--warning)" : fr.baseFill,
              }}
              className={`absolute overflow-hidden rounded-[3px] border px-1.5 text-left font-mono text-[10.5px] leading-[20px] whitespace-nowrap text-ellipsis transition-opacity hover:brightness-115 ${
                matched ? "border-warning font-semibold text-[#1c1713]" : "border-background/50 text-foreground"
              }`}
            >
              {fr.wPct > 4.5 ? fr.name : ""}
            </button>
          );
        })}
      </div>
    </div>
  );
});

const countSamples = (n: number) => `${n} samples`;

/** `amount` says what a number of samples comes to; it must keep its identity between renders. */
export function FlameGraph({
  stacks,
  frames: frameTable,
  highlight = "",
  amount = countSamples,
}: {
  stacks: FoldedStack[];
  frames: readonly ProfileFrame[];
  highlight?: string;
  amount?: (samples: number) => string;
}) {
  const tree = useMemo(() => buildTree(stacks, frameTable), [stacks, frameTable]);
  const [zoomPath, setZoomPath] = useState<string[] | null>(null);
  const [hoverKey, setHoverKey] = useState<string | null>(null);

  const zoomNode = useMemo(() => findNodeByPath(tree, zoomPath), [tree, zoomPath]);
  const activeRoot = zoomNode ?? tree;
  const activeBasePath = zoomNode && zoomPath ? zoomPath : EMPTY_PATH;
  const { frames, maxDepth, byKey } = useMemo(
    () => layoutFrom(activeRoot, activeRoot.total, activeBasePath),
    [activeRoot, activeBasePath],
  );
  const hover = hoverKey ? (byKey.get(hoverKey) ?? null) : null;
  const q = highlight.trim().toLowerCase();
  const totalH = Math.max(120, (maxDepth + 1) * (ROW_H + 2) + 8);

  const handleZoom = useCallback((path: string[]) => {
    setZoomPath(path.length === 0 ? null : path);
  }, []);
  const handleHoverEnter = useCallback((key: string) => {
    setHoverKey(key);
  }, []);
  const handleHoverLeave = useCallback((key: string) => {
    setHoverKey((cur) => (cur === key ? null : cur));
  }, []);

  if (tree.total === 0) {
    return <div className="rounded-lg border border-dashed border-border-strong px-4 py-8 text-center text-[12px] text-muted-foreground">No stack samples to plot.</div>;
  }

  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2 text-[11px] text-muted-foreground">
        <div className="flex flex-wrap items-center gap-3 font-mono">
          <span className="inline-flex items-center gap-1.5">
            <span className="h-2.5 w-2.5 rounded-xs" style={{ background: "color-mix(in oklab, var(--primary) 60%, var(--card))" }} />
            native
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span className="h-2.5 w-2.5 rounded-xs" style={{ background: "color-mix(in oklab, var(--series-3) 60%, var(--card))" }} />
            go / runtime
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span className="h-2.5 w-2.5 rounded-xs" style={{ background: "color-mix(in oklab, var(--frost) 60%, var(--card))" }} />
            kernel
          </span>
        </div>
        <div className="flex items-center gap-2">
          {zoomNode && (
            <button
              type="button"
              onClick={() => setZoomPath(null)}
              title={`Reset zoom (${zoomNode.name})`}
              className="max-w-[260px] truncate rounded-md border border-border-strong bg-muted px-2 py-0.5 font-mono text-[10.5px] text-foreground hover:border-primary hover:text-primary"
            >
              Reset zoom ({zoomNode.name})
            </button>
          )}
          <span className="font-mono text-[10.5px] text-faint">click any frame to zoom</span>
        </div>
      </div>

      <FlamePlot
        frames={frames}
        totalH={totalH}
        treeTotal={tree.total}
        query={q}
        amount={amount}
        onZoom={handleZoom}
        onHoverEnter={handleHoverEnter}
        onHoverLeave={handleHoverLeave}
      />

      <div className="flex min-h-[22px] flex-wrap items-center justify-between gap-2 rounded-md bg-muted/50 px-2.5 py-1 font-mono text-[11px]">
        {hover ? (
          <>
            <span className="truncate text-foreground">{hover.name}</span>
            <span className="num shrink-0 text-muted-foreground">
              {hover.frameType} · total {amount(hover.total)} ({((100 * hover.total) / tree.total).toFixed(1)}%) · self {amount(hover.self)} ({((100 * hover.self) / tree.total).toFixed(1)}%)
            </span>
          </>
        ) : (
          <span className="text-faint">Hover a frame to inspect its total and self/total share.</span>
        )}
      </div>
    </div>
  );
}
