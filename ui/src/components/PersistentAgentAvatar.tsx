import { useId } from "react";
import { buildPersistentAgentAvatar } from "../lib/persistentAgentAvatar";
import { cn } from "@/lib/utils";

export function PersistentAgentAvatar(props: {
  readonly seed: string;
  readonly name?: string | undefined;
  readonly size?: number | undefined;
  readonly className?: string | undefined;
}) {
  const size = props.size ?? 20;
  const spec = buildPersistentAgentAvatar(props.seed);
  const gradientId = useId();
  const gradientCoords =
    spec.bgAngle === "vert"
      ? { x1: "0%", y1: "0%", x2: "0%", y2: "100%" }
      : spec.bgAngle === "horiz"
        ? { x1: "0%", y1: "0%", x2: "100%", y2: "0%" }
        : { x1: "0%", y1: "0%", x2: "100%", y2: "100%" };

  return (
    <svg
      width={size}
      height={size}
      viewBox={spec.viewBox}
      role={props.name ? "img" : undefined}
      aria-label={props.name}
      aria-hidden={props.name ? undefined : true}
      className={cn(
        "shrink-0 overflow-hidden rounded-md ring-1 ring-inset ring-black/15 dark:ring-white/15",
        props.className,
      )}
    >
      <defs>
        <linearGradient id={gradientId} {...gradientCoords}>
          <stop offset="0%" stopColor={spec.bgStart} />
          <stop offset="100%" stopColor={spec.bgEnd} />
        </linearGradient>
      </defs>
      <rect x={0} y={0} width={32} height={32} fill={`url(#${gradientId})`} />
      {spec.shapes.map((shape) => {
        switch (shape.kind) {
          case "rect":
            return (
              <rect
                key={shape.id}
                x={shape.x}
                y={shape.y}
                width={shape.width}
                height={shape.height}
                rx={shape.rx}
                fill={shape.fill}
                stroke={shape.stroke}
                strokeWidth={shape.strokeWidth}
                opacity={shape.opacity}
              />
            );
          case "circle":
            return (
              <circle
                key={shape.id}
                cx={shape.cx}
                cy={shape.cy}
                r={shape.r}
                fill={shape.fill}
                stroke={shape.stroke}
                strokeWidth={shape.strokeWidth}
                opacity={shape.opacity}
              />
            );
          case "ellipse":
            return (
              <ellipse
                key={shape.id}
                cx={shape.cx}
                cy={shape.cy}
                rx={shape.rx}
                ry={shape.ry}
                fill={shape.fill}
                stroke={shape.stroke}
                strokeWidth={shape.strokeWidth}
                opacity={shape.opacity}
              />
            );
          case "path":
            return (
              <path
                key={shape.id}
                d={shape.d}
                fill={shape.fill ?? "none"}
                stroke={shape.stroke}
                strokeWidth={shape.strokeWidth}
                strokeLinecap={shape.strokeLinecap}
                strokeLinejoin={shape.strokeLinejoin}
                opacity={shape.opacity}
              />
            );
          case "polygon":
            return (
              <polygon
                key={shape.id}
                points={shape.points}
                fill={shape.fill}
                stroke={shape.stroke}
                strokeWidth={shape.strokeWidth}
                opacity={shape.opacity}
              />
            );
        }
      })}
    </svg>
  );
}
