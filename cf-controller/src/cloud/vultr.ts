// Vultr's API (https://www.vultr.com/api/), the part cloud nodes use: bare
// metal plans and their stock by region, and making, reading and deleting a
// bare-metal server. Ordinary Vultr VMs have no nested virtualization, so no
// /dev/kvm for Firecracker: cloud nodes are bare metal.
import { ErrorCode, hotbedError } from "../errors.ts";

export const VULTR_API_BASE = "https://api.vultr.com";

/** A plan in stock: what cloud offers lists. */
export interface CloudPlan {
	id: string;
	cpuModel: string;
	cores: number;
	threads: number;
	ramMib: number;
	/** Such as 2x960GB NVMe. */
	disks: string;
	hourlyUsd: number;
	/** The regions it is in stock in now. */
	regions: string[];
}

/** A server as the provider has it. */
export interface CloudInstance {
	id: string;
	/** Vultr's: pending while it installs, active once it runs. */
	status: string;
	powerStatus: string;
	mainIp: string;
}

export interface CreateInstanceSpec {
	plan: string;
	region: string;
	hostname: string;
	label: string;
	/** The first-boot script, which cloud-init runs. */
	userData: string;
	tags: string[];
}

/** A provider of servers cloud nodes run on. */
export interface CloudProvider {
	readonly name: string;
	/** Plans in stock, in region or in any. */
	offers(region: string): Promise<CloudPlan[]>;
	/** Each region's city, by its code. */
	regionNames(): Promise<Record<string, string>>;
	create(spec: CreateInstanceSpec): Promise<CloudInstance>;
	/** The server, or null once it is gone. */
	get(id: string): Promise<CloudInstance | null>;
	/** Deletes the server; one already gone is fine. */
	destroy(id: string): Promise<void>;
}

/** Vultr's Ubuntu 26.04 LTS x64 (GET /v2/os). */
const UBUNTU_2604_OS_ID = 2760;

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
	power_status: string;
	main_ip: string;
}

export class VultrProvider implements CloudProvider {
	readonly name = "vultr";

	constructor(
		private readonly apiKey: string,
		private readonly base = VULTR_API_BASE,
	) {}

	private async call<T>(method: string, path: string, body?: unknown): Promise<T | null> {
		const res = await fetch(`${this.base}${path}`, {
			method,
			headers: {
				Authorization: `Bearer ${this.apiKey}`,
				...(body === undefined ? {} : { "Content-Type": "application/json" }),
			},
			body: body === undefined ? undefined : JSON.stringify(body),
		});
		if (res.status === 404 && method !== "POST") return null;
		const text = await res.text();
		if (!res.ok) {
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

	private async stock(region: string): Promise<Set<string>> {
		const r = await this.call<{ available_plans?: string[] }>(
			"GET",
			`/v2/regions/${encodeURIComponent(region)}/availability?type=vbm`,
		);
		return new Set(r?.available_plans ?? []);
	}

	async offers(region: string): Promise<CloudPlan[]> {
		const plans =
			(await this.call<{ plans_metal: VultrMetalPlan[] }>("GET", "/v2/plans-metal?per_page=500"))
				?.plans_metal ?? [];
		const regions = region ? [region] : [...new Set(plans.flatMap((p) => p.locations))].sort();
		const stock = new Map(
			await Promise.all(regions.map(async (r) => [r, await this.stock(r)] as const)),
		);
		const out: CloudPlan[] = [];
		for (const p of plans) {
			if (p.deploy_ondemand === false) continue;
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
			os_id: UBUNTU_2604_OS_ID,
			hostname: spec.hostname,
			label: spec.label,
			tags: spec.tags,
			user_data: btoa(spec.userData),
			// The first boot formats the disks the OS is not on (bootstrap.ts).
			mdisk_mode: "none",
			activation_email: false,
			enable_ipv6: false,
		});
		if (!r?.bare_metal?.id) {
			throw hotbedError(ErrorCode.ProviderFailed, "vultr made a server but named none");
		}
		return toInstance(r.bare_metal);
	}

	async get(id: string): Promise<CloudInstance | null> {
		const r = await this.call<{ bare_metal: VultrBareMetal }>(
			"GET",
			`/v2/bare-metals/${encodeURIComponent(id)}`,
		);
		return r?.bare_metal ? toInstance(r.bare_metal) : null;
	}

	async destroy(id: string): Promise<void> {
		await this.call("DELETE", `/v2/bare-metals/${encodeURIComponent(id)}`);
	}
}

function toInstance(b: VultrBareMetal): CloudInstance {
	return { id: b.id, status: b.status, powerStatus: b.power_status, mainIp: b.main_ip };
}
