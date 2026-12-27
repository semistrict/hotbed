import { cn } from "@/lib/utils";
import { ThreadDestination } from "./ThreadDestination";

export function T3ThreadTag({ id, url, className = "" }: { id: string; url?: string; className?: string }) {
  return (
    <ThreadDestination id={id} url={url}>
      {({ name, url: href, mark, onClick }) => {
        const label = <>{mark}{id.slice(-8)}</>;
        if (!href) {
          return <span className={cn("inline-flex items-center gap-1", className)} title={`${name} thread ${id}`}>{label}</span>;
        }
        return (
          <a
            href={href}
            onClick={onClick}
            target="_blank"
            rel="noreferrer"
            className={cn("inline-flex items-center gap-1 hover:text-primary hover:underline", className)}
            title={name === "D7" ? `Open in D7 · ${id}` : `Open T3 Code thread ${id}`}
          >
            {label}
            <span aria-hidden="true">↗</span>
          </a>
        );
      }}
    </ThreadDestination>
  );
}
