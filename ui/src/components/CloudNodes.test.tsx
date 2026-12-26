import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it, vi } from "vitest";
import { CloudNodeSchema, CloudNodeState, CloudOfferSchema, ListCloudOffersResponseSchema, StampSchema } from "../api";

vi.mock("@tanstack/react-router", () => ({
  Link: ({ children }: { children?: ReactNode }) => <a>{children}</a>,
}));
vi.mock("@/components/ui/dialog", () => ({
  Dialog: ({ open, children }: { open?: boolean; children?: ReactNode }) => (open ? <div data-open="true">{children}</div> : null),
  DialogContent: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  DialogHeader: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  DialogTitle: ({ children }: { children?: ReactNode }) => <h2>{children}</h2>,
  DialogDescription: ({ children }: { children?: ReactNode }) => <p>{children}</p>,
  DialogFooter: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
}));
vi.mock("@/components/ui/select", () => ({
  Select: ({ value, children }: { value?: string; children?: ReactNode }) => <div data-select-value={value}>{children}</div>,
  SelectTrigger: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  SelectValue: () => null,
  SelectContent: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  SelectItem: ({ value, children }: { value: string; children?: ReactNode }) => <div data-item={value}>{children}</div>,
}));

import { ALL_REGIONS, CloudNodesCard, cloudChoices, CreateCloudNodeDialog, EditCloudNodeIdleDialog } from "./CloudNodes";

const NOW = 1_795_900_000_000;

function render(qc: QueryClient, node: ReactNode) {
  return renderToStaticMarkup(<QueryClientProvider client={qc}>{node}</QueryClientProvider>);
}

describe("CloudNodesCard", () => {
  const nodes = [
    create(CloudNodeSchema, {
      hostname: "vultr-ewr-3f2a",
      plan: "vbm-6c-32gb-amd",
      region: "ewr",
      state: CloudNodeState.READY,
      nodeId: "w1",
      hourlyUsd: 0.41,
      costUsd: 0.41,
      idleDestroyAfter: "30m",
      created: create(StampSchema, { at: BigInt(NOW - 20 * 60_000) }),
    }),
    create(CloudNodeSchema, {
      hostname: "vultr-ewr-9c01",
      plan: "vbm-6c-32gb-amd",
      region: "ewr",
      state: CloudNodeState.DESTROYING,
      detail: "no work for 30m",
      hourlyUsd: 0.41,
      costUsd: 0.82,
      idleDestroyAfter: "30m",
    }),
  ];

  it("lists each cloud node with its state, price, cost so far and why, and offers Destroy only on one still up", () => {
    const qc = new QueryClient();
    qc.setQueryData(["cloud-nodes"], nodes);
    const html = render(qc, <CloudNodesCard canEdit now={NOW} />);
    expect(html).toContain("1 rented · $0.410/h while they run");
    expect(html).toContain("vbm-6c-32gb-amd · ewr · $0.410/h · $0.41 so far · ordered 20m ago · deleted after 30m idle");
    expect(html).toContain(">ready<");
    expect(html).toContain(">destroying<");
    expect(html).toContain("no work for 30m");
    expect(html).toContain('aria-label="Destroy vultr-ewr-3f2a"');
    expect(html).toContain('aria-label="Change idle delete time for vultr-ewr-3f2a"');
    expect(html).toContain("Idle: 30m");
    expect(html).not.toContain('aria-label="Destroy vultr-ewr-9c01"');
    expect(html).not.toContain('aria-label="Change idle delete time for vultr-ewr-9c01"');
    expect(html).toContain("Add cloud node");
  });

  it("shows never auto-deleted when idleDestroyAfter is 0 and hides idle edit while draining", () => {
    const qc = new QueryClient();
    qc.setQueryData(
      ["cloud-nodes"],
      [
        create(CloudNodeSchema, {
          hostname: "vultr-ewr-keep",
          plan: "vbm-6c-32gb-amd",
          region: "ewr",
          state: CloudNodeState.READY,
          nodeId: "w2",
          hourlyUsd: 0.41,
          costUsd: 0.41,
          idleDestroyAfter: "0",
        }),
        create(CloudNodeSchema, {
          hostname: "vultr-ewr-draining",
          plan: "vbm-6c-32gb-amd",
          region: "ewr",
          state: CloudNodeState.DRAINING,
          nodeId: "w3",
          hourlyUsd: 0.41,
          costUsd: 0.41,
          idleDestroyAfter: "30m",
        }),
      ],
    );
    const html = render(qc, <CloudNodesCard canEdit now={NOW} />);
    expect(html).toContain("never auto-deleted");
    expect(html).toContain("Idle: never");
    expect(html).toContain('aria-label="Change idle delete time for vultr-ewr-keep"');
    expect(html).not.toContain('aria-label="Change idle delete time for vultr-ewr-draining"');
  });

  it("shows a reserved node's hard deadline, even one kept while idle", () => {
    const qc = new QueryClient();
    qc.setQueryData(
      ["cloud-nodes"],
      [
        create(CloudNodeSchema, {
          hostname: "aws-us-east-2-1a2b",
          provider: "aws",
          plan: "r8id.2xlarge",
          region: "us-east-2",
          state: CloudNodeState.READY,
          nodeId: "w4",
          hourlyUsd: 0.665,
          idleDestroyAfter: "0",
          reserved: true,
          deleteAt: BigInt(NOW + 3 * 3_600_000),
        }),
      ],
    );
    const html = render(qc, <CloudNodesCard canEdit now={NOW} />);
    expect(html).toContain(">reserved<");
    expect(html).toContain("kept while idle · deleted in 3h 0m at the latest");
    expect(html).not.toContain("never auto-deleted");
  });

  it("gives a member who is no admin neither Add nor Destroy nor idle edit", () => {
    const qc = new QueryClient();
    qc.setQueryData(["cloud-nodes"], nodes);
    const html = render(qc, <CloudNodesCard canEdit={false} now={NOW} />);
    expect(html).not.toContain("Add cloud node");
    expect(html).not.toContain("Destroy vultr-ewr-3f2a");
    expect(html).not.toContain("Change idle delete time for vultr-ewr-3f2a");
  });
});

describe("EditCloudNodeIdleDialog", () => {
  it("opens with the node's current idle delete time, presets, and warns if already past it", () => {
    const qc = new QueryClient();
    const node = create(CloudNodeSchema, {
      hostname: "vultr-ewr-3f2a",
      state: CloudNodeState.READY,
      idleDestroyAfter: "30m",
      lastWorkAt: BigInt(NOW - 45 * 60_000),
    });
    const html = render(qc, <EditCloudNodeIdleDialog node={node} now={NOW} onOpenChange={vi.fn()} />);
    expect(html).toContain("Idle delete time for vultr-ewr-3f2a");
    expect(html).toContain('value="30m"');
    expect(html).toContain("never (0)");
    expect(html).toContain("Last worked 45m 0s ago");
    expect(html).toContain("already past 30m");
  });
});

describe("CreateCloudNodeDialog", () => {
  it("opens on the default region and plan, with only what that region has in stock", () => {
    const qc = new QueryClient();
    qc.setQueryData(
      ["cloud-offers", ""],
      create(ListCloudOffersResponseSchema, {
        defaultRegions: { vultr: "ewr" },
        regionNames: { ewr: "New Jersey", ams: "Amsterdam" },
        defaultPlans: { ewr: "vbm-6c-32gb-amd", ams: "vbm-24c-256gb-amd" },
        offers: [
          create(CloudOfferSchema, { provider: "vultr", plan: "vbm-6c-32gb", cpuModel: "E-2286G", cores: 6, threads: 12, ramGib: 32, disks: "2x960GB SSD", hourlyUsd: 0.253, regions: ["ewr"] }),
          create(CloudOfferSchema, { provider: "vultr", plan: "vbm-6c-32gb-amd", cpuModel: "EPYC 4245P", cores: 6, threads: 12, ramGib: 32, disks: "2x960GB NVMe", hourlyUsd: 0.41, regions: ["ewr", "ams"] }),
          create(CloudOfferSchema, { provider: "vultr", plan: "vbm-24c-256gb-amd", cpuModel: "EPYC 7443P", cores: 24, threads: 48, ramGib: 256, disks: "2x960GB NVMe", hourlyUsd: 1.023, regions: ["ams"] }),
        ],
      }),
    );
    const html = render(qc, <CreateCloudNodeDialog open onOpenChange={vi.fn()} />);
    expect(html).toContain('data-select-value="ewr"');
    expect(html).toContain("New Jersey (ewr)");
    expect(html).toContain("Amsterdam (ams)");
    expect(html).toMatch(/aria-checked="true"[^>]*>.*?vbm-6c-32gb-amd/);
    expect(html).toContain("EPYC 4245P · 6c/12t · 32 GB · 2x960GB NVMe");
    expect(html).toContain("vbm-6c-32gb<");
    expect(html).not.toContain("vbm-24c-256gb-amd");
    expect(html).toContain("Rent for $0.410/h");
    expect(html).toContain('data-select-value="30m"');
  });
});

describe("CreateCloudNodeDialog for a reserved plan", () => {
  it("says that it takes only runs that name it, and when it is deleted", () => {
    const qc = new QueryClient();
    qc.setQueryData(
      ["cloud-offers", ""],
      create(ListCloudOffersResponseSchema, {
        defaultRegions: { aws: "us-east-2" },
        defaultPlans: { "us-east-2": "r8id.2xlarge" },
        unavailable: [{ provider: "vultr", error: "no worker is online to reach Vultr through" }],
        offers: [
          create(CloudOfferSchema, { provider: "aws", plan: "r8id.2xlarge", hourlyUsd: 0.665, regions: ["us-east-2"], reserved: true, defaultMaxLifetime: "4h" }),
        ],
      }),
    );
    const html = render(qc, <CreateCloudNodeDialog open onOpenChange={vi.fn()} />);
    expect(html).toContain("vultr&#x27;s plans are missing: no worker is online to reach Vultr through");
    expect(html).toContain("takes only the runs that name it");
    expect(html).toContain("deleted 4h after its order, whatever runs on it");
  });
});

describe("two providers", () => {
  const offersOf = (defaultRegions: Record<string, string>) => create(ListCloudOffersResponseSchema, {
    defaultRegions,
    regionNames: { ewr: "New Jersey", "us-east-2": "Ohio" },
    defaultPlans: { ewr: "vbm-6c-32gb-amd", "us-east-2": "r8id.2xlarge" },
    offers: [
      create(CloudOfferSchema, { provider: "vultr", plan: "vbm-6c-32gb-amd", hourlyUsd: 0.41, regions: ["ewr"] }),
      create(CloudOfferSchema, { provider: "aws", plan: "r8id.2xlarge", hourlyUsd: 0.665, regions: ["us-east-2"] }),
    ],
    omitted: [
      { provider: "vultr", plan: "vbm-6c-32gb", reason: "too few address bits", regions: ["ewr"] },
      { provider: "aws", plan: "r8id.metal-48xl", reason: "it has 192 vCPUs", regions: ["us-east-2"] },
      { provider: "aws", plan: "c8id.metal-48xl", reason: "no default network there", regions: ["us-east-1"] },
    ],
  });
  const offers = offersOf({ vultr: "ewr", aws: "us-east-2" });
  // It opens on the provider listed first.
  const dialog = (data: typeof offers) => {
    const qc = new QueryClient();
    qc.setQueryData(["cloud-offers", ""], data);
    return render(qc, <CreateCloudNodeDialog open onOpenChange={vi.fn()} />);
  };
  const onVultr = dialog(offers);
  const onAws = dialog(offersOf({ aws: "us-east-2", vultr: "ewr" }));

  it("names every provider, whichever one's plans are shown", () => {
    for (const html of [onVultr, onAws]) {
      expect(html).toMatch(/role="tab"[^>]*>vultr</);
      expect(html).toMatch(/role="tab"[^>]*>aws</);
    }
  });

  it("lists the chosen provider's regions and plans alone, from its own default region", () => {
    expect(onVultr).toContain('data-select-value="ewr"');
    expect(onVultr).toContain("Rent for $0.410/h");
    expect(onVultr).not.toContain("r8id.2xlarge");
    expect(onVultr).not.toContain("Ohio");
    expect(onAws).toContain('data-select-value="us-east-2"');
    expect(onAws).toContain("Ohio (us-east-2)");
    expect(onAws).toContain("Rent for $0.665/h");
    expect(onAws).not.toContain("vbm-6c-32gb-amd");
    expect(onAws).not.toContain("New Jersey");
  });

  it("counts the plans that can't be rented in the chosen region", () => {
    expect(onAws).toContain("Plans you can&#x27;t rent here (1)");
  });

  it("keeps each provider's plans apart in every region too", () => {
    expect(cloudChoices(offers, "vultr", ALL_REGIONS).choices.map((c) => c.key)).toEqual(["vbm-6c-32gb-amd@ewr"]);
    expect(cloudChoices(offers, "aws", ALL_REGIONS)).toMatchObject({ choices: [{ key: "r8id.2xlarge@us-east-2" }], defaultKey: "r8id.2xlarge@us-east-2" });
  });
});

describe("cloudChoices", () => {
  const offers = create(ListCloudOffersResponseSchema, {
    defaultRegions: { vultr: "ewr" },
    regionNames: { ewr: "New Jersey", ams: "Amsterdam", lax: "Los Angeles" },
    defaultPlans: { ewr: "vbm-6c-32gb-amd", ams: "vbm-6c-32gb-amd", lax: "vbm-24c-256gb-amd" },
    offers: [
      create(CloudOfferSchema, { provider: "vultr", plan: "vbm-6c-32gb-amd", cpuModel: "EPYC 4245P", hourlyUsd: 0.41, regions: ["ewr", "ams"] }),
      create(CloudOfferSchema, { provider: "vultr", plan: "vbm-24c-256gb-amd", cpuModel: "EPYC 7443P", hourlyUsd: 1.023, regions: ["lax", "ams"] }),
    ],
  });

  it("lists one region's plans, its default plan the default", () => {
    const { choices, defaultKey } = cloudChoices(offers, "vultr", "lax");
    expect(choices.map((c) => c.key)).toEqual(["vbm-24c-256gb-amd@lax"]);
    expect(defaultKey).toBe("vbm-24c-256gb-amd@lax");
  });

  it("lists every plan in every region it is in stock in, cheapest first and then by city, with the default region's default plan the default", () => {
    const { choices, defaultKey } = cloudChoices(offers, "vultr", ALL_REGIONS);
    expect(choices.map((c) => c.key)).toEqual(["vbm-6c-32gb-amd@ams", "vbm-6c-32gb-amd@ewr", "vbm-24c-256gb-amd@ams", "vbm-24c-256gb-amd@lax"]);
    expect(defaultKey).toBe("vbm-6c-32gb-amd@ewr");
  });

  it("offers All regions in the dialog's region picker", () => {
    const qc = new QueryClient();
    qc.setQueryData(["cloud-offers", ""], offers);
    const html = render(qc, <CreateCloudNodeDialog open onOpenChange={vi.fn()} />);
    expect(html).toContain('<div data-item="*">All regions</div>');
  });
});
