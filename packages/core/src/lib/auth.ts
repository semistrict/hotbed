import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useHotbedEnv, type HotbedHttpClient } from "../api";
import { PROJECT_STORAGE_KEY } from "./project";

/** The signed-in user. Bouncer gives apps no email: a user is their Hotbed username (login). */
export interface AuthUser {
  id: string;
  login: string;
  name: string;
}

export interface AuthOrganization {
  id: string;
  name: string;
  role: string;
}

export interface AuthMe {
  authenticated: boolean;
  authMethod: string;
  /** Sign-in with Bouncer and its organizations; false on an owner-token controller. */
  orgsEnabled: boolean;
  user: AuthUser;
  organization: AuthOrganization | null;
  organizations: AuthOrganization[];
}

export interface OrgMember {
  id: string;
  /** The member's anonymous Bouncer ID (usr_...), "" until they first sign in. */
  userId: string;
  /** Their Hotbed username, "" until they have signed in and picked one. */
  login: string;
  role: string;
  status: string;
  /** Whether the member is the signed-in user. */
  you: boolean;
  createdAt: number;
}

export interface OrgInvitation {
  id: string;
  /** A masked hint of the invited email (e.g. "b***@acme.com"). */
  hint: string;
  state: string;
  role: string;
  expiresAt: number;
  createdAt: number;
  /** Returned once, when the invitation is created. */
  acceptInvitationUrl?: string;
}

export interface OrgMembersResponse {
  organization: AuthOrganization;
  members: OrgMember[];
  invitations: OrgInvitation[];
}

export interface JoinTokenMeta {
  id: string;
  label: string;
  createdBy: string;
  createdAt: number;
  expiresAt: number | null;
  revokedAt: number | null;
}

export interface MintedJoinToken extends JoinTokenMeta {
  token: string;
  orgId?: string;
}

export interface ApiTokenMeta {
  id: string;
  name: string;
  userId: string;
  login: string;
  orgRole: string;
  createdAt: number;
  lastUsedAt: number | null;
  expiresAt: number | null;
  revokedAt: number | null;
}

export interface MintedApiToken extends ApiTokenMeta {
  token: string;
  orgId?: string;
}

export async function fetchAuthMeWith(http: HotbedHttpClient): Promise<AuthMe | null> {
  const res = await http.fetchRaw("/auth/me", {
    headers: { Accept: "application/json" },
  });
  if (res.status === 404 || res.status === 401) return null;
  if (!res.ok) {
    throw new Error(`GET /auth/me: HTTP ${res.status}`);
  }
  return (await res.json()) as AuthMe;
}

/** Whether the signed-in user may change the organization: always on an owner-token controller, else its admins. */
export function isOrgAdmin(auth: AuthMe | null | undefined): boolean {
  if (!auth?.orgsEnabled) return true;
  return auth.organization?.role === "admin";
}

export function isReadOnlyViewer(auth: AuthMe | null | undefined): boolean {
  return Boolean(auth?.orgsEnabled && auth.organization?.role === "viewer");
}

export function useAuthMe(enabled = true) {
  const { http } = useHotbedEnv();
  return useQuery({
    queryKey: ["auth-me", http.baseUrl],
    queryFn: () => fetchAuthMeWith(http),
    enabled,
    staleTime: 30_000,
    retry: false,
  });
}

/** Moves the session into another organization (Bouncer's /auth/switch-org), which has its own cluster. */
export function useSwitchOrganization() {
  const { http, storage, onSessionRotated } = useHotbedEnv();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (organizationId: string) =>
      http.fetchJson<{ user: unknown; session?: string; session_token?: string; refresh_at?: number }>(
        "/auth/switch-org",
        {
          method: "POST",
          body: JSON.stringify({ organization_id: organizationId }),
        },
      ),
    onSuccess: async (res) => {
      const nextToken = (res.session ?? res.session_token ?? "").trim();
      if (nextToken && onSessionRotated) {
        await onSessionRotated({
          sessionToken: nextToken,
          refreshAt: typeof res.refresh_at === "number" && res.refresh_at > 0 ? res.refresh_at : null,
        });
      }
      try {
        storage.removeItem(PROJECT_STORAGE_KEY);
      } catch {
        // ignore storage errors
      }
      await qc.resetQueries();
    },
  });
}

/** Creates an organization, its creator its admin; the controller moves the session into it. */
export function useCreateOrganization() {
  const { http, storage } = useHotbedEnv();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (name: string) =>
      http.fetchJson<{ organization: AuthOrganization }>("/auth/org/create", {
        method: "POST",
        body: JSON.stringify({ name }),
      }),
    onSuccess: async () => {
      try {
        storage.removeItem(PROJECT_STORAGE_KEY);
      } catch {
        // ignore storage errors
      }
      await qc.resetQueries();
    },
  });
}

export function useOrgMembers(enabled: boolean) {
  const { http } = useHotbedEnv();
  return useQuery({
    queryKey: ["org-members"],
    queryFn: () => http.fetchJson<OrgMembersResponse>("/auth/org/members"),
    enabled,
    staleTime: 10_000,
  });
}

export function useInviteMember() {
  const { http } = useHotbedEnv();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (input: { email: string; role?: string }) =>
      http.fetchJson<{ invitation: OrgInvitation }>("/auth/org/invite", {
        method: "POST",
        body: JSON.stringify(input),
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["org-members"] }),
  });
}

export function useRevokeInvitation() {
  const { http } = useHotbedEnv();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (invitationId: string) =>
      http.fetchJson<{ ok: boolean }>(`/auth/org/invitations/${encodeURIComponent(invitationId)}`, {
        method: "DELETE",
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["org-members"] }),
  });
}

export function useRemoveMember() {
  const { http } = useHotbedEnv();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (membershipId: string) =>
      http.fetchJson<{ ok: boolean }>(`/auth/org/members/${encodeURIComponent(membershipId)}`, {
        method: "DELETE",
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["org-members"] }),
  });
}

export function useJoinTokens() {
  const { http } = useHotbedEnv();
  return useQuery({
    queryKey: ["admin-join-tokens"],
    queryFn: () => http.fetchJson<{ orgId?: string; tokens: JoinTokenMeta[] }>("/admin/join-tokens"),
    staleTime: 10_000,
  });
}

export function useCreateJoinToken() {
  const { http } = useHotbedEnv();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (input: { label?: string; expiresInHours?: number }) =>
      http.fetchJson<MintedJoinToken>("/admin/join-tokens", {
        method: "POST",
        body: JSON.stringify(input),
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["admin-join-tokens"] }),
  });
}

export function useRevokeJoinToken() {
  const { http } = useHotbedEnv();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (id: string) =>
      http.fetchJson<{ ok: boolean }>(`/admin/join-tokens/${encodeURIComponent(id)}`, {
        method: "DELETE",
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["admin-join-tokens"] }),
  });
}

export function useApiTokens() {
  const { http } = useHotbedEnv();
  return useQuery({
    queryKey: ["admin-api-tokens"],
    queryFn: () => http.fetchJson<{ orgId?: string; tokens: ApiTokenMeta[] }>("/admin/api-tokens"),
    staleTime: 10_000,
  });
}

export function useCreateApiToken() {
  const { http } = useHotbedEnv();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (input: { name: string; expiresInDays?: number }) =>
      http.fetchJson<MintedApiToken>("/admin/api-tokens", {
        method: "POST",
        body: JSON.stringify(input),
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["admin-api-tokens"] }),
  });
}

export function useRevokeApiToken() {
  const { http } = useHotbedEnv();
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (id: string) =>
      http.fetchJson<{ ok: boolean }>(`/admin/api-tokens/${encodeURIComponent(id)}`, {
        method: "DELETE",
      }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["admin-api-tokens"] }),
  });
}
