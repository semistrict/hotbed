import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { hhmmssms } from "../lib/format";
import { KeptOutputSchema, OutputFilterSchema, OutputLineSchema, OutputQuerySchema, type KeptOutput, type OutputFilter } from "../api";
import { FilteredOutput, keptChoices, keptOutputQuery, LogCard, LogView } from "./Command";
import { ciLogQueryKey, keepPreviousForSameJob } from "./CIRun";
import { fileQuery } from "./Workspace";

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

describe("What hotbed-keep kept of the commands inside a run", () => {
  const render = (kept?: KeptOutput) => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return renderToStaticMarkup(
      <QueryClientProvider client={qc}>
        <LogCard id="c-test" live={false} tty={false} kept={kept} />
      </QueryClientProvider>,
    );
  };

  it("has a Kept view only for a run that kept some, and never opens on it", () => {
    expect(render()).not.toContain(">Kept<");
    expect(render(create(KeptOutputSchema, {}))).not.toContain(">Kept<");
    const html = render(create(KeptOutputSchema, { count: 3 }));
    expect(html).toMatch(/<button[^>]*aria-selected="false"[^>]*>Kept<\/button>/);
    expect(html).toMatch(/<button[^>]*aria-selected="true"[^>]*>Lines<\/button>/);
  });

  it("offers the newest that failed first, by name, then all of them, then the rest by number", () => {
    const kept = create(KeptOutputSchema, {
      count: 4,
      failed: 1,
      commands: [
        { number: 2, command: "./bench.sh", exitCode: 4, ended: true },
        { number: 4, command: "make" },
      ],
    });
    expect(keptChoices(kept)).toEqual([
      { value: "4", label: "4 · not ended · make" },
      { value: "2", label: "2 · exit 4 · ./bench.sh" },
      { value: "all", label: "All of them" },
      { value: "1", label: "1" },
      { value: "3", label: "3" },
    ]);
    // Nor does one whose output is not all there look whole, ended or not.
    const lossy = create(KeptOutputSchema, {
      count: 3,
      incomplete: 3,
      commands: [
        { number: 1, command: "a", exitCode: 0, ended: true, lost: "the worker did not take it" },
        { number: 2, command: "b", exitCode: 1, ended: true, lost: "the worker did not take it" },
        { number: 3, command: "(a pipe)", ended: true, lost: "the worker did not take it" },
      ],
    });
    expect(keptChoices(lossy).map((c) => c.label)).toEqual([
      "3 · not all kept · (a pipe)",
      "2 · exit 1 · not all kept · b",
      "1 · exit 0 · not all kept · a",
      "All of them",
    ]);
    // A run that keeps commands in a loop does not make a list nobody can use.
    expect(keptChoices(create(KeptOutputSchema, { count: 5000 }))).toHaveLength(101);
  });
});

describe("Reading something else than what is shown", () => {
  // Neither says on itself which one it is.
  it("shows nothing of the kept command, or the file, from before while the other is read", () => {
    type Read = { queryKey: readonly unknown[] };
    const kept = (id: string, which: string): Read => keptOutputQuery(id, which, { shown: false, live: false });
    const cases: { first: Read; others: Read[] }[] = [
      { first: kept("c-a", "1"), others: [kept("c-a", "2"), kept("c-a", "all"), kept("c-b", "1")] },
      { first: fileQuery("ws-a", "a.go"), others: [fileQuery("ws-a", "b.go"), fileQuery("ws-b", "a.go")] },
    ];
    for (const { first, others } of cases) {
      for (const other of others) {
        const qc = new QueryClient();
        const options = (q: Read) => qc.defaultQueryOptions({ ...q, enabled: false });
        qc.setQueryData(first.queryKey, { text: "the first" });
        const observer = new QueryObserver(qc, options(first));
        expect(observer.getCurrentResult().data).toEqual({ text: "the first" });
        observer.setOptions(options(other));
        expect(observer.getCurrentResult().data).toBeUndefined();
      }
    }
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
