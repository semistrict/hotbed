import { describe, expect, it, vi } from "vitest";
import { pollDeviceLogin, refreshSessionToken, sessionNeedsRefresh, startDeviceLogin } from "./deviceAuth";
import { createHotbedHttp } from "./http";

describe("Bouncer device login and automatic session refresh", () => {
  it("starts device login and polls until approved with a bws1 session token and refresh_at", async () => {
    const mockFetch = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            user_code: "ABCD-1234",
            verification_uri: "https://bouncer.semistrict.com/device",
            verification_uri_complete: "https://bouncer.semistrict.com/device?code=ABCD-1234",
            expires_in: 600,
            interval: 2,
            device_token: "dev_tok_1",
          }),
          { status: 200 },
        ),
      )
      .mockResolvedValueOnce(new Response(JSON.stringify({ status: "pending", interval: 3 }), { status: 200 }))
      .mockResolvedValueOnce(
        new Response(
          JSON.stringify({
            status: "approved",
            session: "bws1.signed_session_payload",
            refresh_at: 1800000600,
            user: { sub: "usr_1", username: "ramon", name: "Ramon" },
            organization: { id: "org_1", name: "Semistrict", role: "admin" },
          }),
          { status: 200 },
        ),
      );

    const start = await startDeviceLogin("https://hotbed.semistrict.com", mockFetch);
    expect(start.userCode).toBe("ABCD-1234");
    expect(start.verificationUriComplete).toBe("https://bouncer.semistrict.com/device?code=ABCD-1234");
    expect(start.deviceToken).toBe("dev_tok_1");

    const p1 = await pollDeviceLogin("https://hotbed.semistrict.com", start.deviceToken, mockFetch);
    expect(p1).toEqual({ status: "pending", interval: 3 });

    const p2 = await pollDeviceLogin("https://hotbed.semistrict.com", start.deviceToken, mockFetch);
    expect(p2).toEqual({
      status: "approved",
      sessionToken: "bws1.signed_session_payload",
      refreshAt: 1800000600,
      user: { id: "usr_1", login: "ramon", name: "Ramon" },
      organization: { id: "org_1", name: "Semistrict", role: "admin" },
    });

    const [, pollInit] = mockFetch.mock.calls[1]!;
    expect(JSON.parse(String(pollInit?.body))).toEqual({ device_token: "dev_tok_1", mode: "token" });
  });

  it("refreshes a bws1 session token via POST /auth/refresh and checks the 60s refresh margin", async () => {
    const mockFetch = vi.fn<typeof fetch>().mockResolvedValueOnce(
      new Response(
        JSON.stringify({
          session: "bws1.rotated_token",
          refresh_at: 1800001200,
          user: { sub: "usr_1", username: "ramon", name: "Ramon" },
        }),
        { status: 200 },
      ),
    );

    const renewed = await refreshSessionToken("https://hotbed.semistrict.com", "bws1.old_token", mockFetch);
    expect(renewed.sessionToken).toBe("bws1.rotated_token");
    expect(renewed.refreshAt).toBe(1800001200);
    const [url, init] = mockFetch.mock.calls[0]!;
    expect(url).toBe("https://hotbed.semistrict.com/auth/refresh");
    expect(new Headers(init?.headers).get("Authorization")).toBe("Bearer bws1.old_token");

    expect(sessionNeedsRefresh("bws1.tok", 1000, 939_000)).toBe(false);
    expect(sessionNeedsRefresh("bws1.tok", 1000, 940_000)).toBe(true);
    expect(sessionNeedsRefresh("hbu_api_token", 1000, 999_000)).toBe(false);
  });

  it("attaches Bearer authorization header and retries once when onAuthError supplies a refreshed token", async () => {
    let current = "bws1.stale";
    const mockFetch = vi
      .fn<typeof fetch>()
      .mockResolvedValueOnce(new Response(JSON.stringify({ error: "needs refreshing" }), { status: 403 }))
      .mockResolvedValueOnce(new Response(JSON.stringify({ authenticated: true }), { status: 200 }));

    const http = createHotbedHttp({
      baseUrl: "https://hotbed.semistrict.com/",
      getToken: () => current,
      onAuthError: async () => {
        current = "bws1.fresh";
        return current;
      },
      fetch: mockFetch,
    });
    await expect(http.fetchJson("/auth/me")).resolves.toEqual({ authenticated: true });
    expect(mockFetch).toHaveBeenCalledTimes(2);
    expect(new Headers(mockFetch.mock.calls[0]![1]?.headers).get("Authorization")).toBe("Bearer bws1.stale");
    expect(new Headers(mockFetch.mock.calls[1]![1]?.headers).get("Authorization")).toBe("Bearer bws1.fresh");
  });
});
