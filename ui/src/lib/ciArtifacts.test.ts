import { describe, expect, it, vi } from "vitest";
import { ciArtifactFilename, downloadCIArtifact, resolveCIArtifactFetchUrl } from "./ciArtifacts";

describe("ciArtifacts", () => {
  it("keeps /ci-artifacts/ downloads same-origin across custom domains and workers.dev", () => {
    expect(
      resolveCIArtifactFetchUrl(
        "https://hotbed.semistrict.com/ci-artifacts/c1/ci-123/unkernel-torture-hunt",
        "https://hotbed-controller.ramon3525.workers.dev",
      ),
    ).toBe("https://hotbed-controller.ramon3525.workers.dev/ci-artifacts/c1/ci-123/unkernel-torture-hunt");

    expect(
      resolveCIArtifactFetchUrl("/ci-artifacts/c1/ci-123/logs", "https://hotbed.semistrict.com/"),
    ).toBe("https://hotbed.semistrict.com/ci-artifacts/c1/ci-123/logs");
  });

  it("sanitizes artifact download filenames and ensures .tar suffix", () => {
    expect(ciArtifactFilename("unkernel-torture-hunt")).toBe("unkernel-torture-hunt.tar");
    expect(ciArtifactFilename("already.tar")).toBe("already.tar");
    expect(ciArtifactFilename("nested/path\\name")).toBe("nested_path_name.tar");
  });

  it("mints a read-only token, sends Bearer auth, and saves the downloaded tar blob", async () => {
    const getArtifact = vi.fn().mockResolvedValue({
      artifact: {
        runId: "ci-123",
        name: "unkernel-torture-hunt",
        downloadUrl: "https://hotbed.semistrict.com/ci-artifacts/c1/ci-123/unkernel-torture-hunt",
        downloadToken: "ro.9999999999999.sig",
      },
    });
    const fetchImpl = vi.fn().mockResolvedValue(
      new Response(new Uint8Array([1, 2, 3, 4]), { status: 200, headers: { "Content-Type": "application/x-tar" } }),
    );
    const saveBlob = vi.fn();

    await downloadCIArtifact("ci-123", "unkernel-torture-hunt", {
      getArtifact,
      fetchImpl: fetchImpl as unknown as typeof fetch,
      origin: "https://hotbed.semistrict.com",
      saveBlob,
    });

    expect(getArtifact).toHaveBeenCalledWith({ runId: "ci-123", name: "unkernel-torture-hunt" });
    expect(fetchImpl).toHaveBeenCalledWith(
      "https://hotbed.semistrict.com/ci-artifacts/c1/ci-123/unkernel-torture-hunt",
      {
        method: "GET",
        headers: { Authorization: "Bearer ro.9999999999999.sig" },
      },
    );
    expect(saveBlob).toHaveBeenCalledTimes(1);
    const [blob, filename] = saveBlob.mock.calls[0] as [Blob, string];
    expect(filename).toBe("unkernel-torture-hunt.tar");
    expect(blob.size).toBe(4);
  });

  it("surfaces HTTP download failures clearly", async () => {
    const getArtifact = vi.fn().mockResolvedValue({
      artifact: {
        runId: "ci-123",
        name: "missing",
        downloadUrl: "/ci-artifacts/c1/ci-123/missing",
        downloadToken: "ro.9999999999999.sig",
      },
    });
    const fetchImpl = vi.fn().mockResolvedValue(new Response("artifact not found", { status: 404 }));

    await expect(
      downloadCIArtifact("ci-123", "missing", {
        getArtifact,
        fetchImpl: fetchImpl as unknown as typeof fetch,
        origin: "https://hotbed.semistrict.com",
      }),
    ).rejects.toThrow("download failed (HTTP 404): artifact not found");
  });
});
