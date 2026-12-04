import { Cloud, Copy, ExternalLink, KeyRound } from "lucide-react";
import { useState, type FormEvent } from "react";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import type { CloudflareLoginChallenge } from "../api";
import { ago } from "../lib/format";
import {
  useCloudflareCredentials,
  useCompleteCloudflareLogin,
  useDeleteCloudflareCredential,
  usePutCloudflareCredential,
  useStartCloudflareLogin,
} from "../lib/settings";
import { CopyButton } from "./CopyButton";
import { Field, TextInput } from "./ConfigSection";
import { Card, Empty } from "./Panel";

function ErrorAlert({ error }: { error: unknown }) {
  if (!error) return null;
  return (
    <Alert variant="destructive" className="mt-3 border-critical/40 font-mono text-[11px]">
      <AlertDescription className="text-[11px] text-critical">{String(error)}</AlertDescription>
    </Alert>
  );
}

/**
 * The organization's centralized Cloudflare credentials: listed for every
 * member, managed by admins, and proxied into workspaces without exposing
 * raw tokens inside VMs.
 */
export function CloudflareAuthSettings({ orgLabel, canEdit, now }: { orgLabel: string; canEdit: boolean; now: number }) {
  const creds = useCloudflareCredentials();
  const deleteCred = useDeleteCloudflareCredential();
  return (
    <div className="space-y-5">
      <Card
        title="Organization Cloudflare Credentials"
        sub={`Stored write-only inside ${orgLabel}'s isolated Cloudflare Durable Object and proxied into workspaces for cf deploy and wrangler without placing long-lived tokens inside VMs.`}
        right={
          <Badge variant="outline" className="font-mono text-[10.5px] text-muted-foreground">
            <Cloud className="mr-1 size-3" /> org-scoped
          </Badge>
        }
      >
        {creds.isLoading ? (
          <div className="py-6 text-center font-mono text-[11.5px] text-muted-foreground">
            loading Cloudflare credentials…
          </div>
        ) : creds.error ? (
          <ErrorAlert error={creds.error} />
        ) : creds.data && creds.data.length > 0 ? (
          <div className="space-y-2">
            {creds.data.map((c) => (
              <div
                key={c.name}
                className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-border/80 bg-background/40 px-3.5 py-2.5"
              >
                <div className="min-w-0 space-y-0.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-mono text-[12.5px] font-medium text-foreground">{c.name}</span>
                    {c.accountId && (
                      <Badge variant="secondary" className="font-mono text-[10px]">
                        {c.accountId}
                      </Badge>
                    )}
                    {c.refreshable && (
                      <Badge variant="outline" className="border-primary/40 font-mono text-[10px] text-primary">
                        OAuth refreshable
                      </Badge>
                    )}
                  </div>
                  <div className="font-mono text-[11px] text-muted-foreground">
                    {c.email ? `${c.email} · ` : ""}
                    {c.accountName ? `${c.accountName}` : c.accountId ? "account configured" : "default account"}
                    {c.updatedAt > 0n ? ` · updated ${ago(c.updatedAt, now)}` : ""}
                  </div>
                </div>
                {canEdit && (
                  <Button
                    type="button"
                    variant="outline"
                    size="xs"
                    disabled={deleteCred.isPending}
                    onClick={() => deleteCred.mutate(c.name)}
                    className="font-mono text-[10.5px] text-muted-foreground hover:border-critical/60 hover:text-critical"
                  >
                    Remove
                  </Button>
                )}
              </div>
            ))}
          </div>
        ) : (
          <Empty>No Cloudflare credentials configured for this organization yet.</Empty>
        )}
        <ErrorAlert error={deleteCred.error} />
      </Card>

      {canEdit && (
        <div className="grid gap-5 lg:grid-cols-2">
          <CloudflareLoginCard />
          <CloudflareTokenCard />
        </div>
      )}
    </div>
  );
}

function CloudflareLoginCard() {
  const start = useStartCloudflareLogin();
  const complete = useCompleteCloudflareLogin();
  const [form, setForm] = useState({ name: "cloudflare", accountId: "" });
  const [challenge, setChallenge] = useState<CloudflareLoginChallenge | null>(null);

  async function onStart(e: FormEvent) {
    e.preventDefault();
    setChallenge(null);
    try {
      setChallenge(
        await start.mutateAsync({
          name: form.name.trim() || "cloudflare",
          accountId: form.accountId.trim(),
        }),
      );
    } catch {
      // Shown from start.error.
    }
  }

  async function onComplete() {
    if (!challenge) return;
    try {
      await complete.mutateAsync(challenge.loginId);
      setChallenge(null);
    } catch {
      // Shown from complete.error.
    }
  }

  const targetUrl = challenge?.verificationUriComplete || challenge?.verificationUri || "";

  return (
    <Card
      title="Sign in with Cloudflare (OAuth Device Flow)"
      sub="Recommended: mints a refreshable Cloudflare OAuth credential directly on this organization's controller."
    >
      <form onSubmit={onStart} className="space-y-3">
        <div className="grid gap-3 sm:grid-cols-2">
          <Field id="cf-name" label="Credential name">
            <TextInput
              id="cf-name"
              value={form.name}
              onChange={(e) => setForm({ ...form, name: e.target.value })}
              placeholder="cloudflare"
              required
            />
          </Field>
          <Field id="cf-account" label="Account ID (optional)">
            <TextInput
              id="cf-account"
              value={form.accountId}
              onChange={(e) => setForm({ ...form, accountId: e.target.value })}
              placeholder="auto-detected if single account"
            />
          </Field>
        </div>
        <Button type="submit" size="sm" disabled={start.isPending} className="gap-1.5 font-mono text-[11.5px]">
          <KeyRound className="size-3.5" />
          {start.isPending ? "Starting…" : "Start Cloudflare login"}
        </Button>
      </form>

      <ErrorAlert error={start.error ?? complete.error} />

      {challenge && (
        <Alert className="mt-4 rounded-xl border-primary/50 bg-ember-wash/60 p-3.5">
          <AlertTitle className="font-mono text-[11.5px] font-medium text-primary">
            Approve on Cloudflare, then click Complete
          </AlertTitle>
          <AlertDescription className="mt-2 space-y-2.5 text-[12px]">
            <div className="flex flex-wrap items-center gap-2">
              <code className="rounded-lg border border-primary/40 bg-background px-3 py-1 font-mono text-[15px] font-semibold tracking-wider text-foreground">
                {challenge.userCode}
              </code>
              <CopyButton text={challenge.userCode} label="Copy code" icon={<Copy className="size-3" />} />
              <a
                href={targetUrl}
                target="_blank"
                rel="noreferrer"
                className="inline-flex items-center gap-1 font-mono text-[11px] text-primary underline underline-offset-4"
              >
                {challenge.verificationUri}
                <ExternalLink className="size-3" />
              </a>
            </div>
            <div className="flex items-center gap-2">
              <Button
                type="button"
                size="sm"
                disabled={complete.isPending}
                onClick={() => void onComplete()}
                className="font-mono text-[11.5px]"
              >
                {complete.isPending ? "Waiting for Cloudflare…" : "Complete login"}
              </Button>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                onClick={() => setChallenge(null)}
                className="font-mono text-[11px] text-muted-foreground"
              >
                Cancel
              </Button>
            </div>
          </AlertDescription>
        </Alert>
      )}
    </Card>
  );
}

const EMPTY_CF_TOKEN = { name: "cloudflare", accountId: "", accountName: "", email: "", token: "" };

function CloudflareTokenCard() {
  const put = usePutCloudflareCredential();
  const [form, setForm] = useState(EMPTY_CF_TOKEN);
  const ready = form.name.trim() !== "" && form.token.trim() !== "";

  async function onSave(e: FormEvent) {
    e.preventDefault();
    if (!ready) return;
    try {
      await put.mutateAsync({
        name: form.name.trim(),
        accountId: form.accountId.trim(),
        accountName: form.accountName.trim(),
        email: form.email.trim(),
        token: form.token.trim(),
      });
      setForm((f) => ({ ...EMPTY_CF_TOKEN, accountId: f.accountId, email: f.email }));
    } catch {
      // Shown from put.error.
    }
  }

  return (
    <Card
      title="Add Cloudflare API Token"
      sub="Store a scoped Cloudflare API token write-only for headless CI or Workers/Containers deploys."
    >
      <form onSubmit={onSave} className="space-y-3">
        <div className="grid gap-3 sm:grid-cols-2">
          <Field id="cft-name" label="Credential name">
            <TextInput
              id="cft-name"
              value={form.name}
              onChange={(e) => setForm({ ...form, name: e.target.value })}
              placeholder="cloudflare"
              required
            />
          </Field>
          <Field id="cft-account" label="Account ID (optional)">
            <TextInput
              id="cft-account"
              value={form.accountId}
              onChange={(e) => setForm({ ...form, accountId: e.target.value })}
              placeholder="32-char Cloudflare account ID"
            />
          </Field>
          <Field id="cft-email" label="Email (optional)">
            <TextInput
              id="cft-email"
              value={form.email}
              onChange={(e) => setForm({ ...form, email: e.target.value })}
              placeholder="you@example.com"
            />
          </Field>
          <Field id="cft-account-name" label="Account name (optional)">
            <TextInput
              id="cft-account-name"
              value={form.accountName}
              onChange={(e) => setForm({ ...form, accountName: e.target.value })}
              placeholder="Production"
            />
          </Field>
        </div>
        <Field id="cft-token" label="API Token (stored write-only)">
          <TextInput
            id="cft-token"
            type="password"
            value={form.token}
            onChange={(e) => setForm({ ...form, token: e.target.value })}
            placeholder="Cloudflare API token"
            required
          />
        </Field>
        <Button type="submit" size="sm" disabled={put.isPending || !ready} className="font-mono text-[11.5px]">
          {put.isPending ? "Saving…" : "Save credential"}
        </Button>
      </form>
      <ErrorAlert error={put.error} />
    </Card>
  );
}
