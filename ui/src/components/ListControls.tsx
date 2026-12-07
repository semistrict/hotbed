import { Search, X } from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { cn } from "@/lib/utils";

/**
 * The controls above a long list: which slice of it (tabs), what text it
 * holds (search), which values it narrows to (facets), and how many it shows.
 * Every list page lays its controls out the same way, in one row that wraps,
 * so the same control sits in the same place on every page. Pages keep the
 * controls' values in the route's query (ui/AGENTS.md), so these components
 * take a value and report a change; they hold no state of their own beyond
 * the search box's typing.
 */
export function FilterBar({ children, className }: { children: ReactNode; className?: string }) {
  return <div className={cn("rise flex flex-wrap items-center gap-2.5", className)}>{children}</div>;
}

/** Pushes what follows it in a FilterBar to the row's right end, on wide screens. */
export function FilterBarEnd({ children }: { children: ReactNode }) {
  return <div className="flex flex-wrap items-center gap-x-3 gap-y-2 font-mono text-[11px] text-muted-foreground lg:ml-auto">{children}</div>;
}

export interface TabItem<T extends string> {
  value: T;
  label: ReactNode;
  /** How many the tab holds, when known; shown beside its label. */
  count?: number;
}

/** Slices of one list, one chosen. */
export function SegmentTabs<T extends string>({
  value,
  items,
  onChange,
  ariaLabel,
}: {
  value: T;
  items: readonly TabItem<T>[];
  onChange: (value: T) => void;
  ariaLabel: string;
}) {
  return (
    <div className="max-w-full overflow-x-auto no-scrollbar">
      <Tabs value={value} onValueChange={(v) => onChange(v as T)}>
        <TabsList aria-label={ariaLabel} className="border border-border bg-card/70">
          {items.map((t) => (
            <TabsTrigger key={t.value} value={t.value} className="px-2.5 text-[12px] sm:px-3 sm:text-[12.5px]">
              {t.label}
              {t.count !== undefined && t.count > 0 && <span className="num font-mono text-[10.5px] text-muted-foreground">{t.count}</span>}
            </TabsTrigger>
          ))}
        </TabsList>
      </Tabs>
    </div>
  );
}

/**
 * A search box over a value kept elsewhere (the query): it shows what is typed
 * at once and reports it once typing pauses, so a list that refetches or the
 * history it writes to does not move on every key.
 */
export function SearchBox({
  value,
  onChange,
  placeholder,
  ariaLabel,
  className,
  debounceMs = 200,
}: {
  value: string;
  onChange: (value: string) => void;
  placeholder: string;
  ariaLabel?: string;
  className?: string;
  debounceMs?: number;
}) {
  const [typed, setTyped] = useDebouncedValue(value, onChange, debounceMs);
  return (
    <div className={cn("relative w-full sm:w-64", className)}>
      <Search className="pointer-events-none absolute top-1/2 left-2.5 size-3.5 -translate-y-1/2 text-faint" />
      <Input
        type="search"
        value={typed}
        onChange={(e) => setTyped(e.target.value)}
        placeholder={placeholder}
        aria-label={ariaLabel ?? placeholder}
        className="h-8 w-full bg-card pr-7 pl-8 text-[12px] placeholder:text-faint"
      />
      {typed && (
        <button
          type="button"
          onClick={() => {
            setTyped("");
            onChange("");
          }}
          aria-label="Clear search"
          className="absolute top-1/2 right-2 -translate-y-1/2 text-faint hover:text-foreground"
        >
          <X className="size-3.5" />
        </button>
      )}
    </div>
  );
}

/**
 * Text being typed into a value kept elsewhere: the typed text at once, and
 * commit(typed) once it has stood still for ms. When the value changes from
 * outside (Back, a cleared filter), the typed text follows it.
 */
export function useDebouncedValue(value: string, commit: (value: string) => void, ms: number): [string, (v: string) => void] {
  const [typed, setTyped] = useState(value);
  useEffect(() => {
    setTyped(value);
  }, [value]);
  useEffect(() => {
    if (typed === value) return;
    const t = setTimeout(() => commit(typed), ms);
    return () => clearTimeout(t);
  }, [typed, value, commit, ms]);
  return [typed, setTyped];
}

export interface FacetItem<T extends string> {
  value: T;
  label: string;
  count?: number;
}

/** One property a list narrows to, as a labelled select; ALL means no narrowing. */
export const ALL = "__all__";

export function FacetSelect<T extends string>({
  label,
  value,
  items,
  onChange,
  allLabel,
}: {
  label: string;
  /** The chosen value; undefined for all. */
  value: T | undefined;
  items: readonly FacetItem<T>[];
  onChange: (value: T | undefined) => void;
  /** What "no narrowing" reads as; omit for a select that always holds one of items. */
  allLabel?: string;
}) {
  const options: { value: string; label: string }[] = [
    ...(allLabel !== undefined ? [{ value: ALL, label: allLabel }] : []),
    ...items.map((i) => ({ value: i.value, label: i.count !== undefined ? `${i.label} · ${i.count}` : i.label })),
  ];
  return (
    <div className="flex items-center gap-1.5">
      <span>{label}</span>
      <Select items={options} value={value ?? ALL} onValueChange={(v) => v && onChange(v === ALL ? undefined : (v as T))}>
        <SelectTrigger size="sm" aria-label={`Filter by ${label}`} className="bg-card font-mono text-[11.5px] text-foreground">
          <SelectValue />
        </SelectTrigger>
        <SelectContent className="font-mono text-[11.5px]">
          {options.map((o) => (
            <SelectItem key={o.value} value={o.value} className="text-[11.5px]">
              {o.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  );
}

/** "shown of total · clear", when filters narrow a list. */
export function FilterSummary({ shown, total, onClear }: { shown: number; total: number; onClear?: () => void }) {
  return (
    <span className="num font-mono text-[10.5px] text-faint">
      {shown} of {total}
      {onClear && (
        <button type="button" onClick={onClear} className="ml-2 underline-offset-2 hover:text-primary hover:underline">
          clear filters
        </button>
      )}
    </span>
  );
}

/** Counts of each value a list holds, for a facet's options, most common first. */
export function facetCounts<R>(rows: readonly R[], key: (row: R) => string | undefined): FacetItem<string>[] {
  const counts = new Map<string, number>();
  for (const r of rows) {
    const k = key(r);
    if (k) counts.set(k, (counts.get(k) ?? 0) + 1);
  }
  return [...counts.entries()].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0])).map(([value, count]) => ({ value, label: value, count }));
}

/**
 * The first rows of a long list, step at a time: limit grows by step on more(),
 * and goes back to step whenever resetKey (the filters) changes, so narrowing
 * a list always starts from its top.
 */
export function usePaged<R>(rows: readonly R[], step: number, resetKey: string): { visible: R[]; shown: number; total: number; more: () => void } {
  const [limit, setLimit] = useState({ key: resetKey, n: step });
  const n = limit.key === resetKey ? limit.n : step;
  return {
    visible: rows.slice(0, n),
    shown: Math.min(n, rows.length),
    total: rows.length,
    more: () => setLimit({ key: resetKey, n: n + step }),
  };
}

/** The button under a paged list that shows the next step of it. */
export function ShowMore({ shown, total, step, onMore, noun = "more" }: { shown: number; total: number; step: number; onMore: () => void; noun?: string }) {
  if (shown >= total) return null;
  return (
    <div className="mt-3 flex items-center justify-center gap-3 border-t border-border/60 pt-3 font-mono text-[11px] text-muted-foreground">
      <span className="num text-faint">
        {shown} of {total}
      </span>
      <button type="button" onClick={onMore} className="rounded-md border border-border px-2.5 py-1 hover:border-border-strong hover:text-foreground">
        show {Math.min(step, total - shown)} {noun}
      </button>
    </div>
  );
}
