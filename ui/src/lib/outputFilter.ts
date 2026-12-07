import type { OutputFilter } from "../api";

/** Whether f filters anything: a run given no filter shows all its output. */
export function hasOutputFilter(f: OutputFilter | undefined): f is OutputFilter {
  return f !== undefined && (f.grep.length > 0 || f.exclude.length > 0 || f.context !== 0 || f.head !== 0 || f.tail !== 0);
}

/** One shell word, single-quoted, as `hotbed run` takes a pattern. */
function quote(s: string): string {
  return `'${s.replaceAll("'", `'\\''`)}'`;
}

/** f as the `hotbed run` flags that give it, such as `--grep 'FAIL' --tail 40`. */
export function describeOutputFilter(f: OutputFilter): string {
  const parts: string[] = [];
  for (const g of f.grep) parts.push(`--grep ${quote(g)}`);
  for (const x of f.exclude) parts.push(`--exclude ${quote(x)}`);
  if (f.ignoreCase) parts.push("-i");
  if (f.context) parts.push(`--context ${f.context}`);
  if (f.head) parts.push(`--head ${f.head}`);
  if (f.tail) parts.push(`--tail ${f.tail}`);
  return parts.join(" ");
}
