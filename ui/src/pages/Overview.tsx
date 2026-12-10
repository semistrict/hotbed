import { useClusterViewModel, type ProjectBaseRow } from "@hotbed/core/viewmodels";
import { Meter, SegmentedBar } from "../components/charts/Bars";
import { Heatmap } from "../components/charts/Heatmap";
import { LineChart } from "../components/charts/LineChart";
import { SmallMultiples } from "../components/charts/SmallMultiples";
import { EventFeed } from "../components/EventFeed";
import { ClusterGcSection } from "../components/GcPanel";
import { ClusterObjectStoreSection } from "../components/ObjectStorePanel";
import { Card, Empty, StatTile } from "../components/Panel";
import { useNodeColors } from "../lib/data";
import { bytes, compact, percent, speedup } from "../lib/format";

export function OverviewPage() {
  const { derived } = useClusterViewModel();
  const colors = useNodeColors(derived?.s.nodes);
  if (!derived) return null;
  return <Overview derived={derived} colors={colors} />;
}

function Overview({
  derived,
  colors,
}: {
  derived: NonNullable<ReturnType<typeof useClusterViewModel>["derived"]>;
  colors: Map<string, string>;
}) {
  const { s, now, store, arm64Count, amd64Count, oomKills24h, parks24h, medianForkMillis, forks24h, baseRows } = derived;
  const live = s.nodes.filter((n) => n.online && colors.has(n.id));
  const hourLabel = (t: number | bigint) => String(new Date(Number(t)).getHours()).padStart(2, "0");
  const lines = (pick: (v: { cpuBusy: number; memoryUsed: number; memoryPressure: number }) => number) =>
    live.map((n) => ({
      id: n.id,
      label: n.hostname,
      color: colors.get(n.id) ?? "var(--faint)",
      points: (s.series[n.id]?.samples ?? []).map((p) => ({ t: Number(p.t), v: pick(p) })),
    }));

  return (
    <div className="grid grid-cols-12 gap-4">
      <div className="col-span-12 grid grid-cols-2 gap-3 sm:grid-cols-4 xl:grid-cols-8">
        <StatTile label="Nodes" value={now.online} unit={`/ ${now.nodes}`} foot={`${arm64Count} Apple Silicon · ${amd64Count} x86`} delay={80} />
        <StatTile label="Cores busy" value={now.coresBusy.toFixed(0)} unit={`/ ${now.cores}`} trend={<Meter value={now.cores > 0 ? now.coresBusy / now.cores : 0} />} delay={100} />
        <StatTile label="Memory" value={(now.memoryUsed / 1024 ** 3).toFixed(0)} unit="GiB" trend={<Meter value={now.memory > 0 ? now.memoryUsed / now.memory : 0} />} foot={`of ${bytes(now.memory)}`} delay={120} />
        <StatTile label="Running" value={now.running} tone="ember" foot={`${now.servers} dev servers`} delay={140} />
        <StatTile label="Queued" value={now.queued} foot="waiting for room" delay={160} />
        <StatTile label="Parked" value={now.parked} tone="frost" foot={`${bytes(now.swapUsed)} in swap · ${parks24h} today`} delay={180} />
        <StatTile label="OOM kills" value={oomKills24h} tone="good" foot="frozen instead of killed" delay={200} />
        <StatTile label="Median fork" value={medianForkMillis} unit="ms" foot={`${compact(forks24h)} forks today`} delay={220} />
      </div>

      <Card className="col-span-12 lg:col-span-6" title="CPU busy" sub="Share of each node's cores, last 15 minutes, on one scale" delay={240}>
        <SmallMultiples series={lines((p) => p.cpuBusy)} yMax={1} format={(v) => percent(v)} />
      </Card>
      <Card className="col-span-12 lg:col-span-6" title="Memory in use" sub="Share of each node's RAM, last 15 minutes; past 93%, or at 40% memory pressure, a node parks its newest command" delay={260}>
        <SmallMultiples series={lines((p) => p.memoryUsed)} yMax={1} format={(v) => percent(v)} />
      </Card>
      <Card className="col-span-12 lg:col-span-6" title="Memory pressure" sub="PSI some avg10: time any task waited on memory. Admission pauses past 22%." delay={280}>
        <LineChart series={lines((p) => p.memoryPressure)} format={(v) => `${v.toFixed(0)}%`} thresholds={[{ v: 22, label: "nodes hold new work" }]} />
      </Card>
      <Card className="col-span-12 lg:col-span-6" title="Commands" sub="Across the cluster, last 15 minutes" delay={300}>
        <LineChart
          series={[
            { id: "running", label: "running", color: "var(--series-1)", points: s.load.map((l) => ({ t: Number(l.t), v: l.running })) },
            { id: "queued", label: "queued", color: "var(--series-2)", points: s.load.map((l) => ({ t: Number(l.t), v: l.queued })) },
            { id: "parked", label: "parked", color: "var(--series-3)", points: s.load.map((l) => ({ t: Number(l.t), v: l.parked })) },
          ]}
          format={(v) => v.toFixed(0)}
        />
      </Card>

      <Card className="col-span-12 lg:col-span-8" title="CPU by node and hour" sub="Mean share of cores busy, last 24 hours" delay={360}>
        <Heatmap
          rows={s.nodes.map((n) => ({
            id: n.id,
            label: n.hostname,
            cells: (s.nodeHourly[n.id]?.hours ?? []).map((h) => ({ key: String(h.hour), label: `${hourLabel(h.hour)}:00`, v: h.cpuBusy === 0 && !n.online ? null : h.cpuBusy })),
          }))}
          format={(v) => `${percent(v)} busy`}
        />
      </Card>
      <Card className="col-span-12 lg:col-span-4" title="Storage" sub="Forks share their base's blocks; they own only what their builds rewrote" delay={380}>
        <div className="flex items-baseline gap-2">
          <span className="display text-[44px] leading-none font-semibold">{bytes(store.forks)}</span>
          <span className="font-mono text-[11px] text-muted-foreground">added by {store.workspaces} workspaces</span>
        </div>
        <p className="mt-2 text-[12px] leading-relaxed text-muted-foreground">
          {store.workspaces === 0 || store.asCopies <= 0 ? (
            "No active workspaces yet — forks share their base's blocks and own only what their builds rewrite."
          ) : store.forks <= 0 ? (
            <>
              As full copies they would take <span className="num font-mono text-foreground">{bytes(store.asCopies)}</span>. As forks they share all base blocks with no exclusive writes yet.
            </>
          ) : store.asCopies >= store.forks ? (
            <>
              As full copies they would take <span className="num font-mono text-foreground">{bytes(store.asCopies)}</span>. As forks they add only the blocks their builds rewrote:{" "}
              <span className="display text-[15px] font-semibold text-primary italic">{speedup(store.asCopies, store.forks)} less</span>.
            </>
          ) : (
            <>
              As full copies they would take <span className="num font-mono text-foreground">{bytes(store.asCopies)}</span>. Forks currently own{" "}
              <span className="num font-mono text-foreground">{bytes(store.forks)}</span> of rewritten blocks.
            </>
          )}
        </p>
        <div className="mt-5">
          <SegmentedBar
            tall
            format={bytes}
            parts={[
              { id: "bases", label: "warm bases", value: store.bases, color: "var(--series-1)" },
              { id: "forks", label: "fork-owned", value: store.forks, color: "var(--series-2)" },
              { id: "other", label: "other", value: store.other, color: "var(--faint)" },
              { id: "free", label: "free", value: store.free, color: "var(--muted)" },
            ]}
          />
        </div>
      </Card>

      <ClusterObjectStoreSection s={s} colors={colors} />
      <ClusterGcSection now={Number(s.now)} />

      <Card className="col-span-12 lg:col-span-7" title="Live" sub="Everything the cluster did, newest first" delay={400}>
        <EventFeed events={s.events} limit={20} />
      </Card>
      <Card className="col-span-12 lg:col-span-5" title="Bases" sub="Main, built and kept warm on each node that hosts the repo" delay={420}>
        <BaseList rows={baseRows} />
      </Card>
    </div>
  );
}

function BaseList({ rows }: { rows: ProjectBaseRow[] }) {
  if (rows.length === 0) return <Empty>No warm bases yet.</Empty>;
  return (
    <ul className="divide-y divide-border text-[12px]">
      {rows.map(({ project, warm, building, failed, generation: gen }) => (
        <li key={project} className="flex flex-wrap items-center gap-x-3 gap-y-1 py-2">
          <span className="font-mono text-foreground">{project}</span>
          <span className="num font-mono text-faint">g{gen}</span>
          <span className="ml-auto text-muted-foreground">
            <span className="num font-mono text-foreground">{warm}</span> warm
            {failed > 0 && <span className="ml-2 font-mono text-critical">{failed} failed</span>}
          </span>
          {building.length > 0 ? (
            <span className="w-24 sm:w-28">
              <Meter value={building[0]?.progress ?? 0} warn={2} danger={2} />
              <span className="font-mono text-[9.5px] text-primary">building g{building[0]?.generation}</span>
            </span>
          ) : (
            <span className="w-20 text-right font-mono text-[10px] text-faint sm:w-28">up to date</span>
          )}
        </li>
      ))}
    </ul>
  );
}
