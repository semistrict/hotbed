import { describe, expect, it, vi } from "vitest";
import { pollDeviceLogin, startDeviceLogin } from "./deviceAuth";
import { createHotbedHttp } from "./http";

describe("Bouncer device login client", () => {
  it("starts device login and polls until approved with a bws1 session token", async () => {
    const mockFetch = vi.fn<typeof fetch>()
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
            session_token: "bws1.signed_session_payload",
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
      user: { id: "usr_1", login: "ramon", name: "Ramon" },
      organization: { id: "org_1", name: "Semistrict", role: "admin" },
    });

    const [, pollInit] = mockFetch.mock.calls[1]!;
    expect(JSON.parse(String(pollInit?.body))).toEqual({ device_token: "dev_tok_1", mode: "token" });
  });

  it("attaches Bearer authorization header when token is provided to createHotbedHttp", async () => {
    const mockFetch = vi.fn<typeof fetch>().mockResolvedValueOnce(
      new Response(JSON.stringify({ authenticated: true }), { status: 200 }),
    );
    const http = createHotbedHttp({
      baseUrl: "https://hotbed.semistrict.com/",
      getToken: () => "bws1.abc",
      fetch: mockFetch,
    });
    await expect(http.fetchJson("/auth/me")).resolves.toEqual({ authenticated: true });
    const [url, init] = mockFetch.mock.calls[0]!;
    expect(url).toBe("https://hotbed.semistrict.com/auth/me");
    expect(new Headers(init?.headers).get("Authorization")).toBe("Bearer bws1.abc");
  });
});
