import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { hhmmssms } from "../lib/format";
import { OutputFilterSchema, OutputLineSchema, OutputQuerySchema, type OutputFilter } from "../api";
import { FilteredOutput, LogCard, LogView } from "./Command";
import { ciLogQueryKey, keepPreviousForSameJob } from "./CIRun";

describe("Command output timestamps", () => {
  it("renders a Timestamps checkbox in the Output header when viewing lines", () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const html = renderToStaticMarkup(
      <QueryClientProvider client={qc}>
        <LogCard id="c-test" live={false} tty={false} />
      </QueryClientProvider>,
    );
    expect(html).toContain("Timestamps");
    expect(html).toMatch(/<input[^>]*type="checkbox"[^>]*checked=""/);
  });

  it("shows intrinsic-width timestamps with a divider when enabled and hides them when disabled", () => {
    const t1 = BigInt(new Date(2026, 4, 10, 16, 51, 9, 786).getTime());
    const lines = [
      { text: "info: syncing channel updates", at: t1 },
      { text: "dropped marker", at: 0n },
    ];
    const shownHtml = renderToStaticMarkup(<LogView lines={lines} showTimestamps={true} live={true} />);
    expect(shownHtml).toContain(hhmmssms(t1));
    expect(shownHtml).toContain("info: syncing channel updates");
    expect(shownHtml).toContain("border-r");
    // Must not regress to a fixed pixel width that clips wide monospace fonts like Martian Mono.
    expect(shownHtml).not.toMatch(/w-\[\d+px\]/);

    const hiddenHtml = renderToStaticMarkup(<LogView lines={lines} showTimestamps={false} live={true} />);
    expect(hiddenHtml).not.toContain(hhmmssms(t1));
    expect(hiddenHtml).toContain("info: syncing channel updates");
    expect(hiddenHtml).not.toContain("border-r");
  });
});

describe("Command output filters", () => {
  const render = (filter?: OutputFilter) => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return renderToStaticMarkup(
      <QueryClientProvider client={qc}>
        <LogCard id="c-test" live={false} tty={false} filter={filter} />
      </QueryClientProvider>,
    );
  };

  it("opens on the Filtered view, naming the filter, when the run gave one", () => {
    const html = render(create(OutputFilterSchema, { grep: ["FAIL", "it's"], tail: 40 }));
    expect(html).toMatch(/<button[^>]*aria-selected="true"[^>]*>Filtered<\/button>/);
    expect(html).toContain("All lines");
    expect(html).toContain("--grep &#x27;FAIL&#x27; --grep &#x27;it&#x27;\\&#x27;&#x27;s&#x27; --tail 40");
  });

  it("shows no Filtered view, and all lines by default, when the run gave none", () => {
    for (const filter of [undefined, create(OutputFilterSchema, { ignoreCase: true })]) {
      const html = render(filter);
      expect(html).not.toContain("Filtered");
      expect(html).toMatch(/<button[^>]*aria-selected="true"[^>]*>Lines<\/button>/);
    }
  });

  it("numbers filtered lines by their place in the output, marks matches, and says what the filter matched none of", () => {
    const filter = create(OutputFilterSchema, { grep: ["FAIL"] });
    const answer = create(OutputQuerySchema, {
      totalLines: 12n,
      matches: 1n,
      lines: [create(OutputLineSchema, { number: 7n, text: "FAIL a", match: true })],
      omitted: "showing 1 of 3 matching lines",
    });
    const html = renderToStaticMarkup(<FilteredOutput filter={filter} answer={answer} error={null} live={false} />);
    expect(html).toContain(">7<");
    expect(html).toContain("FAIL a");
    expect(html).toContain("font-semibold");
    expect(html).toContain("[showing 1 of 3 matching lines]");

    const none = create(OutputQuerySchema, { totalLines: 12n, matches: 0n, omitted: "the filter --grep 'FAIL' matched none of its 12 lines: --unfiltered reads them all" });
    const noneHtml = renderToStaticMarkup(<FilteredOutput filter={filter} answer={none} error={null} live={false} />);
    expect(noneHtml).toContain("matched none of its 12 lines");
  });

  it("opens on the Terminal view for TTY commands without fetching lines or showing Loading subtitle", () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const html = renderToStaticMarkup(
      <QueryClientProvider client={qc}>
        <LogCard id="c-tty" live={true} tty={true} />
      </QueryClientProvider>,
    );
    expect(html).toMatch(/<button[^>]*aria-selected="true"[^>]*>Terminal<\/button>/);
    expect(html).toContain("Live");
    expect(html).not.toContain("Loading");
    expect(qc.getQueryState(["log", "c-tty"])?.fetchStatus).not.toBe("fetching");
  });
});

describe("CIRun log query helpers", () => {
  it("changes ciLogQueryKey across status transitions and keeps placeholder data only for the same job", () => {
    const runningKey = ciLogQueryKey("run-1", "job-a", 1, "running", 512 * 1024);
    const completedKey = ciLogQueryKey("run-1", "job-a", 1, "completed", 512 * 1024);
    expect(runningKey).not.toEqual(completedKey);
    expect(keepPreviousForSameJob("log-a", { queryKey: runningKey }, "job-a")).toBe("log-a");
    expect(keepPreviousForSameJob("log-a", { queryKey: runningKey }, "job-b")).toBeUndefined();
  });
});
