import { ConnectError } from "@connectrpc/connect";
import { Link } from "@tanstack/react-router";
import { ChevronRight, Clock, Cloud, Plus, Trash2 } from "lucide-react";
import { useMemo, useState } from "react";
import { Alert, AlertDescription } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { CloudNodeState, ErrorInfoSchema, type CloudNode, type CloudOffer, type ListCloudOffersResponse } from "../api";
import { cloudStateLabel, useCloudNodes, useCloudOffers, useCreateCloudNode, useDestroyCloudNode, useUpdateCloudNode, usd } from "../lib/cloud";
import { durationMs } from "../lib/ciTiming";
import { ago } from "../lib/format";
import { Card, Empty } from "./Panel";

/** A failed call's words, with its suggestion. */
export function formatCloudError(err: unknown): string {
  if (err instanceof ConnectError) {
    const info = err.findDetails(ErrorInfoSchema)[0];
    const msg = err.rawMessage || err.message;
    return info?.suggestion ? `${msg} — ${info.suggestion}` : msg;
  }
  return err instanceof Error ? err.message : String(err);
}

function ErrorLine({ error }: { error: unknown }) {
  if (!error) return null;
  return (
    <Alert variant="destructive" className="border-critical/40 font-mono text-[11px]">
      <AlertDescription className="text-[11px] text-critical">{formatCloudError(error)}</AlertDescription>
    </Alert>
  );
}

const STATE_CLASS: Record<CloudNodeState, string> = {
  [CloudNodeState.UNSPECIFIED]: "text-muted-foreground",
  [CloudNodeState.CREATING]: "text-primary",
  [CloudNodeState.BOOTING]: "text-primary",
  [CloudNodeState.READY]: "text-good-ink",
  [CloudNodeState.DRAINING]: "text-warning-ink",
  [CloudNodeState.DESTROYING]: "text-warning-ink",
  [CloudNodeState.DESTROYED]: "text-faint",
  [CloudNodeState.FAILED]: "text-critical",
};

export function CloudStateTag({ state }: { state: CloudNodeState }) {
  const busy =
    state === CloudNodeState.CREATING ||
    state === CloudNodeState.BOOTING ||
    state === CloudNodeState.DRAINING ||
    state === CloudNodeState.DESTROYING;
  return (
    <span className={`inline-flex items-center gap-1.5 font-mono text-[10.5px] whitespace-nowrap ${STATE_CLASS[state]}`}>
      <span className={`inline-block size-1.5 shrink-0 rounded-full bg-current ${busy ? "ember-pulse" : ""}`} aria-hidden />
      {cloudStateLabel(state)}
    </span>
  );
}

/** The region choice that lists every region's plans: no region code is "*". */
export const ALL_REGIONS = "*";

const IDLE_CHOICES = [
  { value: "30m", label: "after 30 minutes idle" },
  { value: "1h", label: "after 1 hour idle" },
  { value: "2h", label: "after 2 hours idle" },
  { value: "0", label: "never (only by hand)" },
];

const EDIT_IDLE_PRESETS = [
  { value: "15m", label: "15m" },
  { value: "30m", label: "30m" },
  { value: "1h", label: "1h" },
  { value: "2h", label: "2h" },
  { value: "4h", label: "4h" },
  { value: "0", label: "never (0)" },
];

const DURATION_UNITS_MS: Record<string, number> = {
  ms: 1,
  s: 1000,
  m: 60_000,
  h: 3_600_000,
  d: 86_400_000,
};

function parseIdleDurationMs(raw: string): number | null {
  const s = raw.trim();
  if (s === "0") return 0;
  const m = /^(\d+)(ms|s|m|h|d)$/.exec(s);
  const unit = m?.[2] ? DURATION_UNITS_MS[m[2]] : undefined;
  if (!m || unit === undefined) return null;
  return Number(m[1]) * unit;
}

/**
 * The organization's cloud nodes: servers rented by the hour, which an
 * admin adds and deletes here. Each is a node like any other once it joined;
 * its server is deleted, and stops costing, once it has had no work for its
 * idle time, or by hand.
 */
export function CloudNodesCard({ canEdit, now, delay = 0 }: { canEdit: boolean; now: number; delay?: number }) {
  const nodes = useCloudNodes();
  const [creating, setCreating] = useState(false);
  const [editIdleTarget, setEditIdleTarget] = useState<CloudNode | null>(null);
  const [destroyTarget, setDestroyTarget] = useState<CloudNode | null>(null);
  // Those whose servers run on: one being deleted costs nothing more once its delete is asked.
  const billing = (nodes.data ?? []).filter((n) => n.state !== CloudNodeState.DESTROYING && n.state !== CloudNodeState.DESTROYED);
  const perHour = billing.reduce((sum, n) => sum + n.hourlyUsd, 0);
  return (
    <Card
      title="Cloud nodes"
      sub={
        billing.length > 0
          ? `${billing.length} rented · ${usd(perHour, 3)}/h while they run · deleted once idle`
          : "Servers on Vultr or AWS, rented by the hour: each joins as a node and is deleted once idle"
      }
      right={
        canEdit && (
          <Button type="button" size="sm" onClick={() => setCreating(true)} className="gap-1.5">
            <Plus className="size-3.5" />
            Add cloud node
          </Button>
        )
      }
      delay={delay}
    >
      {nodes.error ? (
        <ErrorLine error={nodes.error} />
      ) : (nodes.data ?? []).length === 0 ? (
        <Empty>No cloud nodes. {canEdit ? "Add one to rent a server for as long as there is work." : ""}</Empty>
      ) : (
        <div className="space-y-2">
          {(nodes.data ?? []).map((n) => (
            <CloudNodeRow
              key={n.hostname}
              n={n}
              now={now}
              onEditIdle={canEdit ? setEditIdleTarget : undefined}
              onDestroy={canEdit ? setDestroyTarget : undefined}
            />
          ))}
        </div>
      )}
      {canEdit && <CreateCloudNodeDialog open={creating} onOpenChange={setCreating} />}
      {canEdit && <EditCloudNodeIdleDialog node={editIdleTarget} now={now} onOpenChange={(open) => !open && setEditIdleTarget(null)} />}
      <DestroyCloudNodeDialog node={destroyTarget} onOpenChange={(open) => !open && setDestroyTarget(null)} />
    </Card>
  );
}

function CloudNodeRow({
  n,
  now,
  onEditIdle,
  onDestroy,
}: {
  n: CloudNode;
  now: number;
  onEditIdle?: (n: CloudNode) => void;
  onDestroy?: (n: CloudNode) => void;
}) {
  const gone = n.state === CloudNodeState.DESTROYING || n.state === CloudNodeState.DESTROYED;
  const canEditIdle = !gone && n.state !== CloudNodeState.DRAINING;
  const createdAt = n.created?.at ?? 0n;
  return (
    <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-border/80 bg-background/40 px-3.5 py-2.5">
      <div className="min-w-0 space-y-0.5">
        <div className="flex flex-wrap items-center gap-2.5">
          <Cloud className="size-3.5 shrink-0 text-muted-foreground" aria-hidden />
          {(n.state === CloudNodeState.READY || n.state === CloudNodeState.DRAINING) && n.nodeId ? (
            <Link to="/nodes/$hostname" params={{ hostname: n.hostname }} className="font-mono text-[12.5px] font-medium text-foreground hover:text-primary">
              {n.hostname}
            </Link>
          ) : (
            <span className="font-mono text-[12.5px] font-medium text-foreground">{n.hostname}</span>
          )}
          <CloudStateTag state={n.state} />
          {n.reserved && !gone && (
            <span className="font-mono text-[10.5px] text-muted-foreground" title={`Takes only the runs that name it: hotbed run --node ${n.hostname}`}>
              reserved
            </span>
          )}
        </div>
        <div className="font-mono text-[11px] text-muted-foreground">
          {n.plan} · {n.region} · {usd(n.hourlyUsd, 3)}/h · {usd(n.costUsd)} so far
          {createdAt > 0n ? ` · ordered ${ago(createdAt, now)}` : ""}
          {!gone &&
            (n.idleDestroyAfter === "0"
              ? n.deleteAt === undefined
                ? " · never auto-deleted"
                : " · kept while idle"
              : n.idleDestroyAfter
                ? ` · deleted after ${n.idleDestroyAfter} idle`
                : "")}
          {!gone && n.deleteAt !== undefined && ` · deleted in ${durationMs(Math.max(0, Number(n.deleteAt) - now))} at the latest`}
        </div>
        {n.detail && (
          <div className={`font-mono text-[11px] break-words ${n.state === CloudNodeState.FAILED ? "text-critical" : "text-faint"}`}>{n.detail}</div>
        )}
      </div>
      {(onEditIdle || onDestroy) && !gone && (
        <div className="flex items-center gap-1.5">
          {onEditIdle && canEditIdle && (
            <Button
              type="button"
              variant="outline"
              size="xs"
              onClick={() => onEditIdle(n)}
              aria-label={`Change idle delete time for ${n.hostname}`}
              className="gap-1 font-mono text-[10.5px] text-muted-foreground hover:border-primary/60 hover:text-primary"
            >
              <Clock className="size-3" />
              {n.idleDestroyAfter === "0" ? "Idle: never" : `Idle: ${n.idleDestroyAfter || "30m"}`}
            </Button>
          )}
          {onDestroy && (
            <Button
              type="button"
              variant="outline"
              size="xs"
              onClick={() => onDestroy(n)}
              aria-label={`Destroy ${n.hostname}`}
              className="gap-1 font-mono text-[10.5px] text-muted-foreground hover:border-critical/60 hover:text-critical"
            >
              <Trash2 className="size-3" />
              Destroy
            </Button>
          )}
        </div>
      )}
    </div>
  );
}

function offerLine(o: CloudOffer): string {
  return `${o.cpuModel} · ${o.cores}c/${o.threads}t · ${Math.round(o.ramGib)} GB · ${o.disks}`;
}

/** How long a server of this plan may exist, or "" for no limit. */
function lifetimeOf(o: CloudOffer): string {
  return o.defaultMaxLifetime === "0" ? "" : o.defaultMaxLifetime;
}

/** A plan in a region: what cloud create takes. */
export interface CloudChoice {
  key: string;
  offer: CloudOffer;
  region: string;
}

/**
 * The provider's plans offered in region, or with ALL_REGIONS a row for each plan in each region it
 * is in stock in, cheapest first; and the key of the one cloud create takes by default there.
 */
export function cloudChoices(
  data: ListCloudOffersResponse | undefined,
  provider: string,
  region: string,
): { choices: CloudChoice[]; defaultKey: string } {
  const all = region === ALL_REGIONS;
  const city = (r: string) => data?.regionNames[r] ?? r;
  const offers = (data?.offers ?? []).filter((o) => o.provider === provider);
  const choices = offers.flatMap((o) =>
    (all ? o.regions : o.regions.filter((r) => r === region)).map((r) => ({ key: `${o.plan}@${r}`, offer: o, region: r })),
  );
  if (all) choices.sort((a, b) => a.offer.hourlyUsd - b.offer.hourlyUsd || city(a.region).localeCompare(city(b.region)));
  const defaultIn = all ? (data?.defaultRegions[provider] ?? "") : region;
  return { choices, defaultKey: `${data?.defaultPlans[defaultIn] ?? ""}@${defaultIn}` };
}

export function CreateCloudNodeDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const offers = useCloudOffers("", open);
  const create = useCreateCloudNode();
  const [picked, setPicked] = useState("");
  const [region, setRegion] = useState("");
  const [pick, setPick] = useState("");
  const [idle, setIdle] = useState("30m");

  const regionNames = offers.data?.regionNames ?? {};
  const cityOf = (r: string) => regionNames[r] ?? r;
  const defaultRegions = offers.data?.defaultRegions ?? {};
  const providers = Object.keys(defaultRegions);
  const provider = providers.includes(picked) ? picked : (providers[0] ?? "");
  const defaultRegion = defaultRegions[provider] ?? "";
  const chosenRegion = region || defaultRegion;
  const regions = useMemo(() => {
    const set = new Set((offers.data?.offers ?? []).filter((o) => o.provider === provider).flatMap((o) => o.regions));
    if (defaultRegion) set.add(defaultRegion);
    return [...set].sort((a, b) => (regionNames[a] ?? a).localeCompare(regionNames[b] ?? b));
  }, [offers.data, regionNames, provider, defaultRegion]);
  const { choices, defaultKey } = cloudChoices(offers.data, provider, chosenRegion);
  const omitted = (offers.data?.omitted ?? []).filter(
    (o) => o.provider === provider && (chosenRegion === ALL_REGIONS || o.regions.includes(chosenRegion)),
  );
  const chosen = choices.find((c) => c.key === pick) ?? choices.find((c) => c.key === defaultKey) ?? choices[0];

  function pickProvider(next: string) {
    setPicked(next);
    setRegion("");
    setPick("");
    create.reset();
  }

  function close(next: boolean) {
    if (!next && create.isPending) return;
    if (!next) create.reset();
    onOpenChange(next);
  }

  function submit() {
    if (!chosen || create.isPending) return;
    create.mutate(
      { provider: chosen.offer.provider, plan: chosen.offer.plan, region: chosen.region, idleDestroyAfter: idle },
      { onSuccess: () => onOpenChange(false) },
    );
  }

  return (
    <Dialog open={open} onOpenChange={close}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Add a cloud node</DialogTitle>
          <DialogDescription>
            Rents a server, which sets itself up and joins as a worker within some 20 minutes.
          </DialogDescription>
        </DialogHeader>
        {offers.isLoading ? (
          <div className="py-6 text-center font-mono text-[11.5px] text-muted-foreground">asking what is in stock…</div>
        ) : offers.error ? (
          <div className="space-y-2">
            <ErrorLine error={offers.error} />
            <Link to="/settings" search={{ tab: "cloud" }} className="font-mono text-[11.5px] text-primary hover:underline">
              Cloud secrets are in Settings → Cloud
            </Link>
          </div>
        ) : (
          <div className="space-y-4">
            {offers.data?.unavailable.map((u) => (
              <p key={u.provider} className="font-mono text-[11px] text-muted-foreground">
                {u.provider}'s plans are missing: {u.error}
              </p>
            ))}
            <div className="space-y-1.5">
              <span className="eyebrow block">rent from</span>
              <Tabs value={provider} onValueChange={(v) => pickProvider(String(v))}>
                <TabsList aria-label="Rent from" className="border border-border bg-card/70">
                  {providers.map((p) => (
                    <TabsTrigger key={p} value={p} disabled={create.isPending} className="px-3 font-mono text-[12px]">
                      {p}
                    </TabsTrigger>
                  ))}
                </TabsList>
              </Tabs>
            </div>
            <label className="block space-y-1.5">
              <span className="eyebrow">region</span>
              <Select
                items={[{ value: ALL_REGIONS, label: "All regions" }, ...regions.map((r) => ({ value: r, label: `${cityOf(r)} (${r})` }))]}
                value={chosenRegion}
                onValueChange={(v) => v !== null && setRegion(v)}
              >
                <SelectTrigger aria-label="Region" className="w-full font-mono text-[12px]">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent className="font-mono text-[12px]">
                  <SelectItem value={ALL_REGIONS}>All regions</SelectItem>
                  {regions.map((r) => (
                    <SelectItem key={r} value={r}>
                      {regionNames[r] ?? r} ({r})
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </label>
            <fieldset className="space-y-1.5">
              <legend className="eyebrow mb-1.5">plan</legend>
              {choices.length === 0 ? (
                <Empty>Nothing in stock {chosenRegion === ALL_REGIONS ? "anywhere" : `in ${cityOf(chosenRegion)}`} right now.</Empty>
              ) : (
                <div className="max-h-80 space-y-1.5 overflow-y-auto" role="radiogroup" aria-label="Plan">
                  {choices.map((c) => (
                    <button
                      key={c.key}
                      type="button"
                      role="radio"
                      aria-checked={c.key === chosen?.key}
                      onClick={() => setPick(c.key)}
                      className={`flex w-full items-center justify-between gap-3 rounded-lg border px-3 py-2 text-left transition-colors ${
                        c.key === chosen?.key ? "border-primary bg-primary/5" : "border-border hover:border-border-strong"
                      }`}
                    >
                      <span className="min-w-0">
                        <span className="block font-mono text-[12px] text-foreground">
                          {c.offer.plan}
                          {chosenRegion === ALL_REGIONS && <span className="text-muted-foreground"> · {cityOf(c.region)} ({c.region})</span>}
                        </span>
                        <span className="block font-mono text-[10.5px] text-muted-foreground">{offerLine(c.offer)}</span>
                      </span>
                      <span className="shrink-0 font-mono text-[12px] text-foreground">{usd(c.offer.hourlyUsd, 3)}/h</span>
                    </button>
                  ))}
                </div>
              )}
              {omitted.length > 0 && (
                <Collapsible>
                  <CollapsibleTrigger className="group flex cursor-pointer items-center gap-1 font-mono text-[11px] text-muted-foreground hover:text-foreground">
                    <ChevronRight className="size-3 transition-transform group-data-panel-open:rotate-90" />
                    {`Plans you can't rent${chosenRegion === ALL_REGIONS ? "" : " here"} (${new Set(omitted.map((o) => o.plan)).size})`}
                  </CollapsibleTrigger>
                  <CollapsibleContent>
                    <ul className="mt-1.5 max-h-40 space-y-1.5 overflow-y-auto font-mono text-[10.5px] text-muted-foreground">
                      {omitted.map((o) => (
                        <li key={`${o.plan}@${o.regions.join()}`}>
                          <span className="text-foreground">{o.plan}</span>
                          {chosenRegion === ALL_REGIONS && ` · ${o.regions.join(", ")}`}: {o.reason}
                        </li>
                      ))}
                    </ul>
                  </CollapsibleContent>
                </Collapsible>
              )}
            </fieldset>
            <label className="block space-y-1.5">
              <span className="eyebrow">delete its server</span>
              <Select items={IDLE_CHOICES} value={idle} onValueChange={(v) => v !== null && setIdle(v)}>
                <SelectTrigger aria-label="Delete its server" className="w-full font-mono text-[12px]">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent className="font-mono text-[12px]">
                  {IDLE_CHOICES.map((c) => (
                    <SelectItem key={c.value} value={c.value}>
                      {c.label}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </label>
            {chosen && (chosen.offer.reserved || lifetimeOf(chosen.offer)) && (
              <p className="font-mono text-[11px] text-muted-foreground">
                {[
                  chosen.offer.reserved && "It takes only the runs that name it (hotbed run --node HOST).",
                  lifetimeOf(chosen.offer) && `Its server is deleted ${lifetimeOf(chosen.offer)} after its order, whatever runs on it.`,
                ]
                  .filter(Boolean)
                  .join(" ")}
              </p>
            )}
          </div>
        )}
        <ErrorLine error={create.error} />
        <DialogFooter>
          <Button type="button" variant="outline" onClick={() => close(false)} disabled={create.isPending}>
            Cancel
          </Button>
          <Button type="button" onClick={submit} disabled={!chosen || create.isPending}>
            {create.isPending ? "Ordering…" : chosen ? `Rent for ${usd(chosen.offer.hourlyUsd, 3)}/h` : "Rent"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function EditCloudNodeIdleDialog({
  node,
  now,
  onOpenChange,
}: {
  node: CloudNode | null;
  now?: number;
  onOpenChange: (open: boolean) => void;
}) {
  const update = useUpdateCloudNode();
  const [draft, setDraft] = useState<string | null>(null);
  const idle = draft ?? (node?.idleDestroyAfter || "30m");

  function close(next: boolean) {
    if (!next && update.isPending) return;
    if (!next) {
      update.reset();
      setDraft(null);
    }
    onOpenChange(next);
  }

  function submit(e: React.FormEvent) {
    e.preventDefault();
    if (!node || update.isPending || !idle.trim()) return;
    update.mutate(
      { hostname: node.hostname, idleDestroyAfter: idle.trim() },
      {
        onSuccess: () => {
          setDraft(null);
          onOpenChange(false);
        },
      },
    );
  }

  const parsedMs = parseIdleDurationMs(idle);
  const idleSinceMs = node?.state === CloudNodeState.READY && now !== undefined && node.lastWorkAt !== undefined ? Math.max(0, now - Number(node.lastWorkAt)) : null;
  const deletesImmediately = idleSinceMs !== null && parsedMs !== null && parsedMs > 0 && idleSinceMs >= parsedMs;

  return (
    <Dialog open={node !== null} onOpenChange={close}>
      <DialogContent className="sm:max-w-md">
        {node && (
          <form onSubmit={submit} className="space-y-4">
            <DialogHeader>
              <DialogTitle>Idle delete time for {node.hostname}</DialogTitle>
              <DialogDescription>
                How long {node.hostname} may sit without work before its server is deleted automatically. Use a duration such as 30m, 2h, or 0 for never.
              </DialogDescription>
            </DialogHeader>
            <div className="space-y-2.5">
              <label className="block space-y-1.5">
                <span className="eyebrow">delete after idle</span>
                <Input
                  aria-label="Idle delete time"
                  value={idle}
                  onChange={(e) => setDraft(e.target.value)}
                  placeholder="30m, 2h, or 0 for never"
                  disabled={update.isPending}
                  className="font-mono text-[12px]"
                />
              </label>
              <div className="flex flex-wrap gap-1.5" role="group" aria-label="Idle delete presets">
                {EDIT_IDLE_PRESETS.map((p) => {
                  const selected = idle.trim() === p.value;
                  return (
                    <Button
                      key={p.value}
                      type="button"
                      variant={selected ? "default" : "outline"}
                      size="xs"
                      disabled={update.isPending}
                      onClick={() => setDraft(p.value)}
                      className="font-mono text-[11px]"
                    >
                      {p.label}
                    </Button>
                  );
                })}
              </div>
              {deletesImmediately && (
                <p className="font-mono text-[11px] text-warning-ink">
                  Last worked {durationMs(idleSinceMs)} ago — already past {idle.trim()}, so its server will be deleted on the next check unless work starts.
                </p>
              )}
            </div>
            <ErrorLine error={update.error} />
            <DialogFooter>
              <Button type="button" variant="outline" onClick={() => close(false)} disabled={update.isPending}>
                Cancel
              </Button>
              <Button type="submit" disabled={!idle.trim() || update.isPending}>
                {update.isPending ? "Saving…" : "Save"}
              </Button>
            </DialogFooter>
          </form>
        )}
      </DialogContent>
    </Dialog>
  );
}

export function DestroyCloudNodeDialog({ node, onOpenChange }: { node: CloudNode | null; onOpenChange: (open: boolean) => void }) {
  const destroy = useDestroyCloudNode();
  const [force, setForce] = useState(false);
  function close(next: boolean) {
    if (!next && destroy.isPending) return;
    if (!next) {
      destroy.reset();
      setForce(false);
    }
    onOpenChange(next);
  }
  return (
    <AlertDialog open={node !== null} onOpenChange={close}>
      <AlertDialogContent className="sm:max-w-md">
        {node && (
          <>
            <AlertDialogHeader>
              <AlertDialogTitle>Destroy {node.hostname}?</AlertDialogTitle>
              <AlertDialogDescription>
                Live-migrates active workspaces, running jobs, and sandboxes off {node.hostname} to another compatible node first, then deletes its server
                ({usd(node.hourlyUsd, 3)}/h, {usd(node.costUsd)} so far) and retires the node. If migration fails, the server is kept running unless you
                force deletion.
              </AlertDialogDescription>
            </AlertDialogHeader>
            <label className="flex cursor-pointer items-center gap-2 font-mono text-[11.5px] text-muted-foreground">
              <input
                type="checkbox"
                checked={force}
                disabled={destroy.isPending}
                onChange={(e) => setForce(e.target.checked)}
                className="size-3.5 accent-destructive"
              />
              <span>Force destroy immediately without migrating running workspaces</span>
            </label>
            <ErrorLine error={destroy.error} />
            <AlertDialogFooter>
              <AlertDialogCancel disabled={destroy.isPending}>Cancel</AlertDialogCancel>
              <AlertDialogAction
                type="button"
                variant="destructive"
                disabled={destroy.isPending}
                onClick={() =>
                  destroy.mutate(
                    { hostname: node.hostname, force },
                    {
                      onSuccess: () => {
                        setForce(false);
                        onOpenChange(false);
                      },
                    },
                  )
                }
                className="bg-destructive text-destructive-foreground hover:bg-destructive/90 dark:bg-destructive dark:hover:bg-destructive/90"
              >
                {destroy.isPending ? (force ? "Destroying…" : "Migrating & destroying…") : force ? "Force destroy" : "Migrate & destroy"}
              </AlertDialogAction>
            </AlertDialogFooter>
          </>
        )}
      </AlertDialogContent>
    </AlertDialog>
  );
}
