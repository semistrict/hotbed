import type { CommandProgress } from "../api";
import { ago, duration, hhmmss } from "../lib/format";
import { Card } from "./Panel";

/** Formats a 0–100 completion percentage cleanly (e.g. "92%" or "37.5%"). */
export function formatProgressPercent(percent: number): string {
  const clamped = Math.max(0, Math.min(100, Number.isFinite(percent) ? percent : 0));
  const rounded = Math.round(clamped * 10) / 10;
  return Number.isInteger(rounded) ? `${rounded}%` : `${rounded.toFixed(1)}%`;
}

/** True when p carries any user-visible status, percentage, count, or ETA. */
export function hasCommandProgress(p?: CommandProgress): p is CommandProgress {
  if (!p) return false;
  return Boolean(
    p.status ||
      p.percent !== undefined ||
      (p.total !== undefined && p.total > 0n) ||
      (p.etaSeconds !== undefined && p.etaSeconds > 0n),
  );
}

/** Flat text representation for table search filters and tooltips. */
export function progressSearchText(p?: CommandProgress): string {
  if (!hasCommandProgress(p)) return "";
  const parts: string[] = [];
  if (p.percent !== undefined) parts.push(formatProgressPercent(p.percent));
  if (p.total !== undefined && p.total > 0n) parts.push(`${p.done ?? 0n}/${p.total}`);
  if (p.status) parts.push(p.status);
  if (p.etaSeconds !== undefined && p.etaSeconds > 0n) parts.push(`ETA ${duration(Number(p.etaSeconds))}`);
  return parts.join(" ");
}

function ProgressBar({ percent, tall = false, label }: { percent: number; tall?: boolean; label?: string }) {
  const clamped = Math.max(0, Math.min(100, Number.isFinite(percent) ? percent : 0));
  const color = clamped >= 100 ? "var(--good)" : "var(--primary)";
  return (
    <div
      role="progressbar"
      aria-label={label || "Command progress"}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={Math.round(clamped * 10) / 10}
      className={`relative w-full overflow-hidden rounded-full ${tall ? "h-2" : "h-1.5"}`}
      style={{ background: `color-mix(in oklab, ${color} 18%, transparent)` }}
    >
      <div
        className="h-full rounded-full transition-[width] duration-500"
        style={{ width: `${clamped}%`, background: color }}
      />
    </div>
  );
}

/** Compact inline progress bar + status for command tables and session lists. */
export function CommandProgressInline({
  progress,
  now,
  className = "",
}: {
  progress?: CommandProgress;
  now?: number;
  className?: string;
}) {
  if (!hasCommandProgress(progress)) return null;
  const pct = progress.percent;
  const hasCount = progress.total !== undefined && progress.total > 0n;
  const hasEta = progress.etaSeconds !== undefined && progress.etaSeconds > 0n;
  const updatedTitle =
    progress.updatedAt > 0n && now !== undefined
      ? `updated ${ago(progress.updatedAt, now)} (${hhmmss(progress.updatedAt)})`
      : undefined;

  return (
    <div className={`space-y-1 ${className}`} title={updatedTitle}>
      <div className="flex flex-wrap items-baseline gap-x-1.5 gap-y-0.5 text-[11px] leading-snug">
        {pct !== undefined && (
          <span className="num shrink-0 font-mono font-semibold text-primary">
            {formatProgressPercent(pct)}
          </span>
        )}
        {hasCount && (
          <span className="num shrink-0 font-mono text-[10px] text-muted-foreground">
            ({String(progress.done ?? 0n)}/{String(progress.total)})
          </span>
        )}
        {progress.status && (
          <span className="min-w-0 font-sans text-foreground/90 break-words">
            {progress.status}
          </span>
        )}
        {hasEta && (
          <span className="num shrink-0 font-mono text-[10px] text-faint">
            ETA {duration(Number(progress.etaSeconds))}
          </span>
        )}
      </div>
      {pct !== undefined && <ProgressBar percent={pct} label={progress.status || "Command progress"} />}
    </div>
  );
}

/** Prominent progress card for the Command detail page. */
export function CommandProgressCard({
  progress,
  live,
  now,
}: {
  progress?: CommandProgress;
  live: boolean;
  now: number;
}) {
  if (!hasCommandProgress(progress)) return null;
  const pct = progress.percent;
  const hasCount = progress.total !== undefined && progress.total > 0n;
  const hasEta = progress.etaSeconds !== undefined && progress.etaSeconds > 0n;
  const sub =
    progress.updatedAt > 0n
      ? `updated ${ago(progress.updatedAt, now)} (${hhmmss(progress.updatedAt)})`
      : "reported via HOTBED_PROGRESS_URL";

  return (
    <Card
      title={live ? "Progress" : "Last reported progress"}
      sub={sub}
      right={
        <div className="flex items-baseline gap-2 font-mono">
          {hasCount && (
            <span className="num text-[11.5px] text-muted-foreground">
              {String(progress.done ?? 0n)} / {String(progress.total)}
            </span>
          )}
          {hasEta && (
            <span className="num text-[11.5px] text-faint">
              ETA {duration(Number(progress.etaSeconds))}
            </span>
          )}
          {pct !== undefined && (
            <span className="num text-[16px] font-semibold text-primary">
              {formatProgressPercent(pct)}
            </span>
          )}
        </div>
      }
    >
      <div className="space-y-2.5">
        {progress.status && (
          <p className="font-sans text-[13.5px] font-medium text-foreground">
            {progress.status}
          </p>
        )}
        {pct !== undefined && <ProgressBar percent={pct} tall label={progress.status || "Command progress"} />}
      </div>
    </Card>
  );
}
