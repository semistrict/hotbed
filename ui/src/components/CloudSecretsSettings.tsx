import { KeyRound } from "lucide-react";
import { useState } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Textarea } from "@/components/ui/textarea";
import type { CloudSecret } from "../api";
import { useCloudSecrets, useDeleteCloudSecret, usePutCloudSecret } from "../lib/cloud";
import { ago } from "../lib/format";
import { formatCloudError } from "./CloudNodes";
import { TextInput } from "./ConfigSection";
import { Card, Empty } from "./Panel";

/**
 * The secrets cloud nodes are made with: the providers' keys, and cladefsd's
 * bucket environment and master key, which each new server's first boot
 * installs. Write-only: the controller never hands one back.
 */
export function CloudSecretsSettings({ orgLabel, canEdit, now }: { orgLabel: string; canEdit: boolean; now: number }) {
  const secrets = useCloudSecrets();
  return (
    <Card
      title="Cloud node secrets"
      sub={`Stored write-only inside ${orgLabel}'s Cloudflare Durable Object. A new cloud node's first boot gets the cladefs ones; the providers' keys never leave the controller.`}
      right={
        <Badge variant="outline" className="font-mono text-[10.5px] text-muted-foreground">
          <KeyRound className="mr-1 size-3" /> write-only
        </Badge>
      }
    >
      {secrets.isLoading ? (
        <div className="py-6 text-center font-mono text-[11.5px] text-muted-foreground">loading cloud secrets…</div>
      ) : secrets.error ? (
        <div className="font-mono text-[11px] text-critical">{formatCloudError(secrets.error)}</div>
      ) : (secrets.data ?? []).length === 0 ? (
        <Empty>No cloud secrets are known.</Empty>
      ) : (
        <div className="space-y-3">
          {(secrets.data ?? []).map((s) => (
            <SecretRow key={s.name} s={s} canEdit={canEdit} now={now} />
          ))}
        </div>
      )}
    </Card>
  );
}

function SecretRow({ s, canEdit, now }: { s: CloudSecret; canEdit: boolean; now: number }) {
  const put = usePutCloudSecret();
  const del = useDeleteCloudSecret();
  const [value, setValue] = useState("");
  const [editing, setEditing] = useState(false);
  const multiline = s.name !== "vultr";
  return (
    <div className="space-y-2 rounded-xl border border-border/80 bg-background/40 px-3.5 py-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0 space-y-0.5">
          <div className="flex flex-wrap items-center gap-2">
            <span className="font-mono text-[12.5px] font-medium text-foreground">{s.name}</span>
            {s.set ? (
              <Badge variant="secondary" className="font-mono text-[10px]">
                set {s.updatedAt > 0n ? ago(s.updatedAt, now) : ""}
                {s.updatedBy ? ` by ${s.updatedBy}` : ""}
              </Badge>
            ) : (
              <Badge variant="outline" className="border-warning/40 font-mono text-[10px] text-warning-ink">
                not set
              </Badge>
            )}
          </div>
          <div className="text-[11.5px] text-muted-foreground">{s.help}</div>
        </div>
        {canEdit && !editing && (
          <div className="flex gap-1.5">
            <Button type="button" variant="outline" size="xs" onClick={() => setEditing(true)} className="font-mono text-[10.5px]">
              {s.set ? "Replace" : "Set"}
            </Button>
            {s.set && (
              <Button
                type="button"
                variant="outline"
                size="xs"
                disabled={del.isPending}
                onClick={() => del.mutate(s.name)}
                className="font-mono text-[10.5px] text-muted-foreground hover:border-critical/60 hover:text-critical"
              >
                Remove
              </Button>
            )}
          </div>
        )}
      </div>
      {editing && (
        <form
          className="space-y-2"
          onSubmit={(e) => {
            e.preventDefault();
            put.mutate(
              { name: s.name, value },
              {
                onSuccess: () => {
                  setValue("");
                  setEditing(false);
                },
              },
            );
          }}
        >
          {multiline ? (
            <Textarea
              aria-label={s.name}
              value={value}
              onChange={(e) => setValue(e.target.value)}
              rows={4}
              spellCheck={false}
              autoComplete="off"
              className="font-mono text-[11.5px]"
            />
          ) : (
            <TextInput aria-label={s.name} type="password" value={value} onChange={(e) => setValue(e.target.value)} autoComplete="off" />
          )}
          <div className="flex gap-1.5">
            <Button type="submit" size="xs" disabled={!value.trim() || put.isPending} className="font-mono text-[10.5px]">
              {put.isPending ? "Saving…" : "Save"}
            </Button>
            <Button
              type="button"
              variant="outline"
              size="xs"
              disabled={put.isPending}
              onClick={() => {
                setValue("");
                setEditing(false);
                put.reset();
              }}
              className="font-mono text-[10.5px]"
            >
              Cancel
            </Button>
          </div>
        </form>
      )}
      {(put.error || del.error) && <div className="font-mono text-[11px] text-critical">{formatCloudError(put.error ?? del.error)}</div>}
    </div>
  );
}
