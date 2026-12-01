import { ConnectError } from "@connectrpc/connect";
import { Link } from "@tanstack/react-router";
import { Cloud, Plus, Trash2 } from "lucide-react";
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
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { CloudNodeState, ErrorInfoSchema, type CloudNode, type CloudOffer, type ListCloudOffersResponse } from "../api";
import { cloudStateLabel, useCloudNodes, useCloudOffers, useCreateCloudNode, useDestroyCloudNode, usd } from "../lib/cloud";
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

/**
 * The organization's cloud nodes: bare metal rented by the hour, which an
 * admin adds and deletes here. Each is a node like any other once it joined;
 * its server is deleted, and stops costing, once it has had no work for its
 * idle time, or by hand.
 */
export function CloudNodesCard({ canEdit, now, delay = 0 }: { canEdit: boolean; now: number; delay?: number }) {
  const nodes = useCloudNodes();
  const [creating, setCreating] = useState(false);
  const [destroyTarget, setDestroyTarget] = useState<CloudNode | null>(null);
  // Those whose servers run on: one being deleted costs nothing more once its delete is asked.
  const billing = (nodes.data ?? []).filter((n) => n.state !== CloudNodeState.DESTROYING && n.state !== CloudNodeState.DESTROYED);
  const perHour = billing.reduce((sum, n) => sum + n.hourlyUsd, 0);
  return (
    <Card
      title="Cloud nodes"
      sub={
        billing.length > 0
          ? `${billing.length} rented · ${usd(perHour, 3)}/h while they run · bare metal on Vultr, deleted once idle`
          : "Bare metal on Vultr, rented by the hour: each joins as a node and is deleted once idle"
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
            <CloudNodeRow key={n.hostname} n={n} now={now} onDestroy={canEdit ? setDestroyTarget : undefined} />
          ))}
        </div>
      )}
      {canEdit && <CreateCloudNodeDialog open={creating} onOpenChange={setCreating} />}
      <DestroyCloudNodeDialog node={destroyTarget} onOpenChange={(open) => !open && setDestroyTarget(null)} />
    </Card>
  );
}

function CloudNodeRow({ n, now, onDestroy }: { n: CloudNode; now: number; onDestroy?: (n: CloudNode) => void }) {
  const gone = n.state === CloudNodeState.DESTROYING || n.state === CloudNodeState.DESTROYED;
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
        </div>
        <div className="font-mono text-[11px] text-muted-foreground">
          {n.plan} · {n.region} · {usd(n.hourlyUsd, 3)}/h · {usd(n.costUsd)} so far
          {createdAt > 0n ? ` · ordered ${ago(createdAt, now)}` : ""}
          {n.idleDestroyAfter && n.idleDestroyAfter !== "0" && !gone ? ` · deleted after ${n.idleDestroyAfter} idle` : ""}
        </div>
        {n.detail && (
          <div className={`font-mono text-[11px] break-words ${n.state === CloudNodeState.FAILED ? "text-critical" : "text-faint"}`}>{n.detail}</div>
        )}
      </div>
      {onDestroy && !gone && (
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
  );
}

function offerLine(o: CloudOffer): string {
  return `${o.cpuModel} · ${o.cores}c/${o.threads}t · ${Math.round(o.ramGib)} GB · ${o.disks}`;
}

/** A plan in a region: what cloud create takes. */
export interface CloudChoice {
  key: string;
  offer: CloudOffer;
  region: string;
}

/**
 * The plans offered in region, or with ALL_REGIONS a row for each plan in each region it is in
 * stock in, cheapest first; and the key of the one cloud create takes by default there.
 */
export function cloudChoices(data: ListCloudOffersResponse | undefined, region: string): { choices: CloudChoice[]; defaultKey: string } {
  const all = region === ALL_REGIONS;
  const city = (r: string) => data?.regionNames[r] ?? r;
  const choices = (data?.offers ?? []).flatMap((o) =>
    (all ? o.regions : o.regions.filter((r) => r === region)).map((r) => ({ key: `${o.plan}@${r}`, offer: o, region: r })),
  );
  if (all) choices.sort((a, b) => a.offer.hourlyUsd - b.offer.hourlyUsd || city(a.region).localeCompare(city(b.region)));
  const defaultIn = all ? (data?.defaultRegion ?? "") : region;
  return { choices, defaultKey: `${data?.defaultPlans[defaultIn] ?? ""}@${defaultIn}` };
}

export function CreateCloudNodeDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const offers = useCloudOffers("", open);
  const create = useCreateCloudNode();
  const [region, setRegion] = useState("");
  const [pick, setPick] = useState("");
  const [idle, setIdle] = useState("30m");

  const regionNames = offers.data?.regionNames ?? {};
  const cityOf = (r: string) => regionNames[r] ?? r;
  const defaultRegion = offers.data?.defaultRegion ?? "";
  const chosenRegion = region || defaultRegion;
  const regions = useMemo(() => {
    const set = new Set((offers.data?.offers ?? []).flatMap((o) => o.regions));
    if (offers.data?.defaultRegion) set.add(offers.data.defaultRegion);
    return [...set].sort((a, b) => (regionNames[a] ?? a).localeCompare(regionNames[b] ?? b));
  }, [offers.data, regionNames]);
  const { choices, defaultKey } = cloudChoices(offers.data, chosenRegion);
  const chosen = choices.find((c) => c.key === pick) ?? choices.find((c) => c.key === defaultKey) ?? choices[0];

  function close(next: boolean) {
    if (!next && create.isPending) return;
    if (!next) create.reset();
    onOpenChange(next);
  }

  function submit() {
    if (!chosen || create.isPending) return;
    create.mutate({ plan: chosen.offer.plan, region: chosen.region, idleDestroyAfter: idle }, { onSuccess: () => onOpenChange(false) });
  }

  return (
    <Dialog open={open} onOpenChange={close}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Add a cloud node</DialogTitle>
          <DialogDescription>
            Rents a bare-metal server on Vultr, billed by the hour, which sets itself up and joins as a worker in some 10 to 20 minutes.
          </DialogDescription>
        </DialogHeader>
        {offers.isLoading ? (
          <div className="py-6 text-center font-mono text-[11.5px] text-muted-foreground">asking Vultr what is in stock…</div>
        ) : offers.error ? (
          <div className="space-y-2">
            <ErrorLine error={offers.error} />
            <Link to="/settings" search={{ tab: "cloud" }} className="font-mono text-[11.5px] text-primary hover:underline">
              Cloud secrets are in Settings → Cloud
            </Link>
          </div>
        ) : (
          <div className="space-y-4">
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
                Live-migrates active workspaces, running jobs, and sandboxes off {node.hostname} to another compatible node first, then deletes its server on
                Vultr ({usd(node.hourlyUsd, 3)}/h, {usd(node.costUsd)} so far) and retires the node. If migration fails, the server is kept running unless you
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
