// Vultr's API (https://www.vultr.com/api/), the part cloud nodes use: bare
// metal plans and their stock by region, and making, listing and deleting
// bare-metal servers. Ordinary Vultr VMs have no nested virtualization, so no
// /dev/kvm for Firecracker: its cloud nodes are bare metal. Vultr refuses
// every request from Cloudflare Workers (an nginx 403 at its edge, whatever
// the key), so the controller's go through a worker (relay.ts).
import { ErrorCode, hotbedError } from "../errors.ts";
import { CLOUD_POLICIES } from "./policies.ts";
import type {
	CloudFetch,
	CloudInstance,
	CloudPlan,
	CloudProvider,
	CreateInstanceSpec,
} from "./provider.ts";

export const VULTR_API_BASE = "https://api.vultr.com";

/**
 * Vultr's Ubuntu 24.04 LTS x64 (GET /v2/os): its bare metal refuses 26.04
 * ("This OS currently cannot be used with the selected plan", 2026-11-28).
 * Its kernel (6.8) has the cachestat and MGLRU cladefsd needs.
 */
const UBUNTU_2404_OS_ID = 2284;

/**
 * Why a CPU can't run Firecracker's VMs, or "". Firecracker puts device memory
 * at 512 GiB guest-physical, which KVM refuses on a CPU of under 40 physical
 * address bits (internal/vm/kvm_linux.go): client-die Intel Xeon E-2100/2200/
 * 2300/2400 and E3-1200/1500 lines have <= 39 PA bits (Vultr's vbm-8c-132gb-v2,
 * an E-2388G, booted no VM, 2026-11-29; vbm-4c-32gb is an E3-1270, #19917).
 */
export function unfitCpu(cpuModel: string): string {
	if (/^(Intel )?(Xeon )?E-2\d{3}/.test(cpuModel)) {
		return `its ${cpuModel} has 39 physical address bits; Firecracker's VMs need 40`;
	}
	if (/^(Intel )?(Xeon )?E3-1\d{3}/.test(cpuModel)) {
		return `its ${cpuModel} has <= 39 physical address bits; Firecracker's VMs need 40`;
	}
	return "";
}

interface VultrMetalPlan {
	id: string;
	cpu_model: string;
	cpu_cores: number;
	cpu_threads: number;
	ram: number;
	disk: number;
	disk_count: number;
	type: string;
	hourly_cost: number;
	locations: string[];
	deploy_ondemand?: boolean;
}

interface VultrBareMetal {
	id: string;
	status: string;
	main_ip: string;
	label?: string;
	tags?: string[];
	region?: string;
}

/** Maximum concurrent Vultr regional availability lookups in offers(""). */
export const VULTR_STOCK_CONCURRENCY = 6;
/** Maximum automatic retries for idempotent GET requests that hit Vultr 429. */
const VULTR_GET_429_RETRIES = 3;
const VULTR_GET_429_BASE_DELAY_MS = 350;

export class VultrProvider implements CloudProvider {
	constructor(
		private readonly apiKey: string,
		private readonly fetchVia: CloudFetch,
		private readonly base = VULTR_API_BASE,
		private readonly sleep: (ms: number) => Promise<void> = (ms) =>
			new Promise((resolve) => setTimeout(resolve, ms)),
	) {}

	private async call<T>(method: string, path: string, body?: unknown): Promise<T | null> {
		const maxAttempts = method === "GET" ? VULTR_GET_429_RETRIES + 1 : 1;
		for (let attempt = 0; attempt < maxAttempts; attempt++) {
			const res = await this.fetchVia(
				method,
				`${this.base}${path}`,
				{
					Authorization: `Bearer ${this.apiKey}`,
					...(body === undefined ? {} : { "Content-Type": "application/json" }),
				},
				body === undefined ? undefined : JSON.stringify(body),
			);
			const text = res.text;
			if (res.status === 404 && method !== "POST") return null;
			if (res.status === 429 && attempt + 1 < maxAttempts) {
				await this.sleep(VULTR_GET_429_BASE_DELAY_MS * 2 ** attempt);
				continue;
			}
			if (res.status < 200 || res.status >= 300) {
				let msg = text.trim();
				try {
					msg = (JSON.parse(text) as { error?: string }).error || msg;
				} catch {
					// Not JSON: the body as it came.
				}
				const denied = res.status === 401 || res.status === 403;
				const err = hotbedError(
					denied ? ErrorCode.NotAuthorized : ErrorCode.ProviderFailed,
					`vultr ${method} ${path}: ${res.status} ${msg}`,
					{ retryable: res.status === 429 || res.status >= 500 },
				);
				throw denied
					? err.withSuggestion(
							"check the Vultr API key (hotbed cloud set-secret vultr --file -) and that its access control allows any IP",
						)
					: err;
			}
			return text ? (JSON.parse(text) as T) : ({} as T);
		}
		throw hotbedError(
			ErrorCode.ProviderFailed,
			`vultr ${method} ${path}: 429 rate limit exceeded`,
			{
				retryable: true,
			},
		);
	}

	private async stock(region: string): Promise<Set<string>> {
		const r = await this.call<{ available_plans?: string[] }>(
			"GET",
			`/v2/regions/${encodeURIComponent(region)}/availability?type=vbm`,
		);
		return new Set(r?.available_plans ?? []);
	}

	async offers(region: string): Promise<CloudPlan[]> {
		const plans = (
			(await this.call<{ plans_metal: VultrMetalPlan[] }>("GET", "/v2/plans-metal?per_page=500"))
				?.plans_metal ?? []
		).filter((p) => p.deploy_ondemand !== false);
		const regions = region ? [region] : [...new Set(plans.flatMap((p) => p.locations))].sort();
		const stock = new Map<string, Set<string>>();
		let next = 0;
		const workers = Math.min(VULTR_STOCK_CONCURRENCY, regions.length);
		await Promise.all(
			Array.from({ length: workers }, async () => {
				while (next < regions.length) {
					const r = regions[next++];
					if (r !== undefined) {
						stock.set(r, await this.stock(r));
					}
				}
			}),
		);
		const out: CloudPlan[] = [];
		for (const p of plans) {
			const inStock = regions.filter((r) => stock.get(r)?.has(p.id));
			if (inStock.length === 0) continue;
			out.push({
				id: p.id,
				cpuModel: p.cpu_model,
				cores: p.cpu_cores,
				threads: p.cpu_threads,
				ramMib: p.ram,
				disks: `${p.disk_count}x${p.disk}GB ${p.type}`,
				hourlyUsd: p.hourly_cost,
				regions: inStock,
				unfit: unfitCpu(p.cpu_model),
			});
		}
		return out.sort((a, b) => a.hourlyUsd - b.hourlyUsd || a.id.localeCompare(b.id));
	}

	async regionNames(): Promise<Record<string, string>> {
		const r = await this.call<{ regions: { id: string; city: string }[] }>(
			"GET",
			"/v2/regions?per_page=500",
		);
		return Object.fromEntries((r?.regions ?? []).map((x) => [x.id, x.city]));
	}

	async create(spec: CreateInstanceSpec): Promise<CloudInstance> {
		const r = await this.call<{ bare_metal: VultrBareMetal }>("POST", "/v2/bare-metals", {
			region: spec.region,
			plan: spec.plan,
			os_id: UBUNTU_2404_OS_ID,
			hostname: spec.hostname,
			label: spec.label,
			tags: [spec.tag],
			user_data: btoa(spec.userData),
			// The first boot formats the disks the OS is not on (bootstrap.ts).
			mdisk_mode: "none",
			activation_email: false,
			enable_ipv6: false,
		});
		if (!r?.bare_metal?.id) {
			// Whether it made one is unknown: the reconciler looks for it by its label.
			throw hotbedError(ErrorCode.ProviderFailed, "vultr took the order but named no server", {
				retryable: true,
			});
		}
		return toInstance(r.bare_metal);
	}

	/** Asks what is in stock, which a key that does not work is refused. */
	async verify(): Promise<void> {
		await this.offers(CLOUD_POLICIES.vultr.defaultRegion);
	}

	readonly regions = [];

	async list(tag: string): Promise<CloudInstance[]> {
		const out: CloudInstance[] = [];
		let cursor = "";
		for (let page = 0; page < 100; page++) {
			const r = await this.call<{
				bare_metals: VultrBareMetal[];
				meta?: { links?: { next?: string } };
			}>(
				"GET",
				`/v2/bare-metals?per_page=500${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`,
			);
			for (const b of r?.bare_metals ?? []) {
				if (b.tags?.includes(tag)) out.push(toInstance(b));
			}
			cursor = r?.meta?.links?.next ?? "";
			if (!cursor) return out;
		}
		throw hotbedError(
			ErrorCode.ProviderFailed,
			"vultr lists more than 100 pages of bare-metal servers",
		);
	}

	async findOrder(): Promise<null> {
		return null;
	}

	async destroy({ id }: { id: string }): Promise<boolean> {
		return (await this.call("DELETE", `/v2/bare-metals/${encodeURIComponent(id)}`)) === null;
	}
}

function toInstance(b: VultrBareMetal): CloudInstance {
	return {
		id: b.id,
		region: b.region ?? "",
		status: b.status,
		installed: b.status === "active",
		gone: false,
		mainIp: b.main_ip,
		label: b.label ?? "",
		orderId: "",
	};
}
