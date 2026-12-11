import { AlertTriangle, ChevronDown, ChevronRight, Columns2, FileCode2, Folder, Rows3, Sparkles } from "lucide-react";
import { useMemo, useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { DiffFilterKind, type DiffFile, type Review, type ReviewWalkthrough } from "../api";
import {
  type NewPendingReviewComment,
  type PendingReviewComment,
} from "../lib/pendingReview";
import {
  buildFileStepsIndex,
  buildFileTree,
  buildHunkStepsIndex,
  filterKindLabel,
  splitPath,
  type FileStepRef,
  type FileTreeNode,
} from "../lib/walkthrough";
import { DiffHunkView, type DiffLayoutStyle } from "./DiffHunkView";
import { Card, Empty } from "./Panel";

const STATUS_BADGE: Record<string, { letter: string; className: string }> = {
  added: { letter: "A", className: "text-good-ink" },
  deleted: { letter: "D", className: "text-critical" },
  renamed: { letter: "R", className: "text-frost" },
  binary: { letter: "B", className: "text-faint" },
  modified: { letter: "M", className: "text-warning-ink" },
};

export interface ReviewFilesViewProps {
  review: Review;
  walkthrough: ReviewWalkthrough;
  selectedFile?: string;
  now: number;
  diffStyle: DiffLayoutStyle;
  pendingComments?: readonly PendingReviewComment[];
  onAddPending?: (input: NewPendingReviewComment) => void;
  onUpdatePending?: (id: string, text: string) => void;
  onDeletePending?: (id: string) => void;
  onDiffStyleChange: (next: DiffLayoutStyle) => void;
  onSelectFile: (path: string | undefined) => void;
  onJumpStep: (stepIndex: number) => void;
  onJumpFinding: (findingId: number) => void;
}

export function ReviewFilesView({
  review,
  walkthrough,
  selectedFile,
  now,
  diffStyle,
  pendingComments = [],
  onAddPending,
  onUpdatePending,
  onDeletePending,
  onDiffStyleChange,
  onSelectFile,
  onJumpStep,
  onJumpFinding,
}: ReviewFilesViewProps) {
  const [essentialOnly, setEssentialOnly] = useState(true);
  const [query, setQuery] = useState("");

  const fileSteps = useMemo(() => buildFileStepsIndex(walkthrough), [walkthrough]);
  const hunkSteps = useMemo(() => buildHunkStepsIndex(walkthrough), [walkthrough]);

  const findingsByPath = useMemo(() => {
    const map = new Map<string, number>();
    for (const f of review.findings) {
      const paths = new Set(f.locations.map((l) => l.path));
      for (const p of paths) {
        map.set(p, (map.get(p) ?? 0) + 1);
      }
    }
    return map;
  }, [review.findings]);

  const hunksByPath = useMemo(() => {
    const map = new Map<string, ReviewWalkthrough["hunks"]>();
    for (const h of walkthrough.hunks) {
      let arr = map.get(h.path);
      if (!arr) {
        arr = [];
        map.set(h.path, arr);
      }
      arr.push(h);
    }
    return map;
  }, [walkthrough.hunks]);

  const isFileEssential = (f: DiffFile) => {
    const steps = fileSteps.get(f.path) ?? [];
    if (steps.some((s) => !s.isOther)) return true;
    return f.filterKind === DiffFilterKind.ESSENTIAL || f.filterKind === DiffFilterKind.UNSPECIFIED;
  };

  const filteredFiles = useMemo(() => {
    const q = query.trim().toLowerCase();
    return walkthrough.files.filter((f) => {
      if (essentialOnly && !isFileEssential(f)) return false;
      if (q && !f.path.toLowerCase().includes(q) && !f.oldPath.toLowerCase().includes(q)) return false;
      return true;
    });
  }, [walkthrough.files, essentialOnly, query, fileSteps]);

  const tree = useMemo(() => buildFileTree(filteredFiles), [filteredFiles]);

  const activeFiles = useMemo(() => {
    if (selectedFile) {
      const exact = filteredFiles.find((f) => f.path === selectedFile) ?? walkthrough.files.find((f) => f.path === selectedFile);
      if (exact) return [exact];
    }
    return filteredFiles;
  }, [selectedFile, filteredFiles, walkthrough.files]);

  return (
    <div className="space-y-4">
      {/* Toolbar */}
      <div className="flex flex-wrap items-center gap-2.5">
        <div className="inline-flex rounded-lg border border-border bg-card p-0.5 font-mono text-[11px]">
          <button
            type="button"
            onClick={() => setEssentialOnly(true)}
            className={`inline-flex items-center gap-1.5 rounded-md px-2.5 py-1 transition-colors ${
              essentialOnly ? "bg-ember-wash text-primary font-medium" : "text-muted-foreground hover:text-foreground"
            }`}
          >
            <Sparkles className="size-3" />
            Essential only ({walkthrough.files.filter(isFileEssential).length})
          </button>
          <button
            type="button"
            onClick={() => setEssentialOnly(false)}
            className={`rounded-md px-2.5 py-1 transition-colors ${
              !essentialOnly ? "bg-muted text-foreground font-medium" : "text-muted-foreground hover:text-foreground"
            }`}
          >
            All files ({walkthrough.files.length})
          </button>
        </div>

        <Input
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          placeholder="Filter files…"
          aria-label="Filter files"
          className="h-8 max-w-xs bg-card text-[12px]"
        />

        <div className="inline-flex rounded-lg border border-border bg-card p-0.5 font-mono text-[11px] sm:ml-auto">
          <button
            type="button"
            onClick={() => onDiffStyleChange("unified")}
            className={`inline-flex items-center gap-1 rounded-md px-2.5 py-1 transition-colors ${
              diffStyle === "unified" ? "bg-muted text-foreground font-medium" : "text-muted-foreground hover:text-foreground"
            }`}
            title="Unified inline diff"
          >
            <Rows3 className="size-3" />
            Unified
          </button>
          <button
            type="button"
            onClick={() => onDiffStyleChange("split")}
            className={`inline-flex items-center gap-1 rounded-md px-2.5 py-1 transition-colors ${
              diffStyle === "split" ? "bg-muted text-foreground font-medium" : "text-muted-foreground hover:text-foreground"
            }`}
            title="Side-by-side split diff"
          >
            <Columns2 className="size-3" />
            Split
          </button>
        </div>

        {selectedFile && (
          <Button
            type="button"
            size="sm"
            variant="outline"
            onClick={() => onSelectFile(undefined)}
            className="h-8 font-mono text-[11px]"
          >
            Show all {filteredFiles.length} files
          </Button>
        )}
      </div>

      <div className="grid gap-6 lg:grid-cols-[270px_minmax(0,1fr)] lg:items-start">
        {/* Left File Tree */}
        <aside className="rounded-xl border border-border bg-card p-2.5 lg:sticky lg:top-4 lg:max-h-[calc(100vh-3rem)] lg:overflow-y-auto">
          <div className="eyebrow mb-2 px-1">Files ({filteredFiles.length})</div>
          {tree.length === 0 ? (
            <div className="px-2 py-4 font-mono text-[11px] text-faint">No matching files.</div>
          ) : (
            <TreeList
              nodes={tree}
              selectedFile={selectedFile}
              fileSteps={fileSteps}
              findingsByPath={findingsByPath}
              onSelectFile={onSelectFile}
            />
          )}
        </aside>

        {/* Right File Diffs */}
        <div className="min-w-0 space-y-5">
          {activeFiles.length === 0 ? (
            <Card>
              <Empty>No files match this filter. Toggle "All files" to see generated, import-only, or non-essential files.</Empty>
            </Card>
          ) : (
            activeFiles.map((file) => {
              const allHunks = hunksByPath.get(file.path) ?? [];
              const visibleHunks = essentialOnly
                ? allHunks.filter((h) => {
                    const hs = hunkSteps.get(h.id) ?? [];
                    if (hs.some((s) => !s.isOther)) return true;
                    return h.filterKind === DiffFilterKind.ESSENTIAL || h.filterKind === DiffFilterKind.UNSPECIFIED;
                  })
                : allHunks;
              const hiddenCount = allHunks.length - visibleHunks.length;
              const stepsForFile = fileSteps.get(file.path) ?? [];
              const { dir, base } = splitPath(file.path);

              return (
                <section key={file.path} className="space-y-3">
                  <div className="flex flex-wrap items-center gap-2 border-b border-border/70 pb-1.5">
                    <span className={`font-mono text-[11px] font-semibold ${(STATUS_BADGE[file.status] ?? STATUS_BADGE.modified)!.className}`}>
                      {(STATUS_BADGE[file.status] ?? STATUS_BADGE.modified)!.letter}
                    </span>
                    <h3 className="font-mono text-[12.5px]">
                      {dir && <span className="text-muted-foreground">{dir}</span>}
                      <span className="font-semibold text-foreground">{base}</span>
                    </h3>
                    {file.oldPath && file.oldPath !== file.path && (
                      <span className="font-mono text-[10.5px] text-faint">← {file.oldPath}</span>
                    )}
                    <span className="font-mono text-[11px] num">
                      {file.additions > 0 && <span className="text-good-ink">+{file.additions}</span>}
                      {file.additions > 0 && file.deletions > 0 && " "}
                      {file.deletions > 0 && <span className="text-critical">-{file.deletions}</span>}
                    </span>
                    {file.filterKind !== DiffFilterKind.ESSENTIAL && file.filterKind !== DiffFilterKind.UNSPECIFIED && (
                      <Badge variant="outline" className="h-auto rounded px-1.5 py-0.5 font-mono text-[10px] font-normal text-muted-foreground">
                        {filterKindLabel(file.filterKind)}
                      </Badge>
                    )}
                    {stepsForFile.length > 0 && (
                      <div className="flex flex-wrap items-center gap-1 sm:ml-auto">
                        {stepsForFile.map((s) => (
                          <button
                            key={s.stepIndex}
                            type="button"
                            onClick={() => onJumpStep(s.stepIndex)}
                            title={`Jump to Step ${s.stepIndex}: ${s.stepTitle}`}
                            className={`rounded border px-1.5 py-0.5 font-mono text-[10px] transition-colors ${
                              s.isOther
                                ? "border-border text-faint hover:text-foreground"
                                : "border-primary/40 bg-ember-wash text-primary hover:bg-primary/20"
                            }`}
                          >
                            {s.isOther ? "Other" : `Step ${s.stepIndex}`}
                          </button>
                        ))}
                      </div>
                    )}
                  </div>

                  {visibleHunks.length === 0 ? (
                    <div className="rounded-lg border border-border/70 bg-muted/25 px-3 py-2 font-mono text-[11px] text-muted-foreground">
                      {file.status === "binary"
                        ? "Binary file changed."
                        : hiddenCount > 0
                          ? `${hiddenCount} non-essential hunk${hiddenCount === 1 ? "" : "s"} hidden by Essential filter.`
                          : "No diff hunks (empty or mode-only change)."}
                    </div>
                  ) : (
                    visibleHunks.map((h) => {
                      const owning = hunkSteps.get(h.id) ?? [];
                      return (
                        <DiffHunkView
                          key={h.id}
                          reviewId={review.id}
                          hunk={h}
                          language={file.language || "text"}
                          stepIndex={owning[0]?.stepIndex ?? 0}
                          fileSteps={owning}
                          hunkSteps={hunkSteps}
                          findings={review.findings}
                          events={review.events}
                          pendingComments={pendingComments}
                          now={now}
                          diffStyle={diffStyle}
                          onAddPending={onAddPending}
                          onUpdatePending={onUpdatePending}
                          onDeletePending={onDeletePending}
                          onJumpStep={onJumpStep}
                          onJumpFinding={onJumpFinding}
                        />
                      );
                    })
                  )}
                </section>
              );
            })
          )}
        </div>
      </div>
    </div>
  );
}

function TreeList({
  nodes,
  selectedFile,
  fileSteps,
  findingsByPath,
  onSelectFile,
  depth = 0,
}: {
  nodes: readonly FileTreeNode[];
  selectedFile?: string;
  fileSteps: ReadonlyMap<string, readonly FileStepRef[]>;
  findingsByPath: ReadonlyMap<string, number>;
  onSelectFile: (path: string | undefined) => void;
  depth?: number;
}) {
  return (
    <ul className="space-y-0.5">
      {nodes.map((node) =>
        node.file ? (
          <TreeFileRow
            key={node.path}
            node={node}
            file={node.file}
            depth={depth}
            selected={selectedFile === node.path}
            steps={fileSteps.get(node.path) ?? []}
            findingCount={findingsByPath.get(node.path) ?? 0}
            onSelect={() => onSelectFile(selectedFile === node.path ? undefined : node.path)}
          />
        ) : (
          <TreeDirRow
            key={node.path}
            node={node}
            depth={depth}
            selectedFile={selectedFile}
            fileSteps={fileSteps}
            findingsByPath={findingsByPath}
            onSelectFile={onSelectFile}
          />
        ),
      )}
    </ul>
  );
}

function TreeDirRow({
  node,
  depth,
  selectedFile,
  fileSteps,
  findingsByPath,
  onSelectFile,
}: {
  node: FileTreeNode;
  depth: number;
  selectedFile?: string;
  fileSteps: ReadonlyMap<string, readonly FileStepRef[]>;
  findingsByPath: ReadonlyMap<string, number>;
  onSelectFile: (path: string | undefined) => void;
}) {
  const [open, setOpen] = useState(true);
  return (
    <li>
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        style={{ paddingLeft: `${depth * 10 + 6}px` }}
        className="flex w-full items-center gap-1.5 rounded-md py-1 pr-2 text-left font-mono text-[11px] text-muted-foreground hover:bg-muted/50 hover:text-foreground"
      >
        {open ? <ChevronDown className="size-3 shrink-0" /> : <ChevronRight className="size-3 shrink-0" />}
        <Folder className="size-3 shrink-0 text-faint" />
        <span className="truncate">{node.name}</span>
      </button>
      {open && (
        <TreeList
          nodes={node.children}
          selectedFile={selectedFile}
          fileSteps={fileSteps}
          findingsByPath={findingsByPath}
          onSelectFile={onSelectFile}
          depth={depth + 1}
        />
      )}
    </li>
  );
}

function TreeFileRow({
  node,
  file,
  depth,
  selected,
  steps,
  findingCount,
  onSelect,
}: {
  node: FileTreeNode;
  file: DiffFile;
  depth: number;
  selected: boolean;
  steps: readonly FileStepRef[];
  findingCount: number;
  onSelect: () => void;
}) {
  const st = STATUS_BADGE[file.status] ?? STATUS_BADGE.modified!;
  return (
    <li>
      <button
        type="button"
        onClick={onSelect}
        style={{ paddingLeft: `${depth * 10 + 8}px` }}
        title={file.path}
        className={`flex w-full items-center gap-1.5 rounded-md py-1 pr-2 text-left font-mono text-[11px] transition-colors ${
          selected ? "bg-ember-wash text-foreground font-medium" : "text-muted-foreground hover:bg-muted/60 hover:text-foreground"
        }`}
      >
        <FileCode2 className="size-3 shrink-0 text-faint" />
        <span className="min-w-0 flex-1 truncate">{node.name}</span>
        {findingCount > 0 && (
          <span className="inline-flex items-center gap-0.5 text-[10px] text-critical">
            <AlertTriangle className="size-2.5" />
            {findingCount}
          </span>
        )}
        {steps.length > 0 && (
          <span className="shrink-0 text-[9.5px] text-faint">
            {steps
              .slice(0, 2)
              .map((s) => (s.isOther ? "oth" : `S${s.stepIndex}`))
              .join(",")}
            {steps.length > 2 ? "…" : ""}
          </span>
        )}
        <span className={`shrink-0 text-[10px] font-semibold ${st.className}`}>{st.letter}</span>
      </button>
    </li>
  );
}
