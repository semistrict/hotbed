// What a provider of rented servers does for cloud nodes, whoever it is:
// vultr.ts and aws.ts implement it, and policies.ts says how the controller
// treats each one's servers.

/** Makes one HTTP call to a provider's API. */
export type CloudFetch = (
	method: string,
	url: string,
	headers: Record<string, string>,
	body?: string,
	/** How long it may take, where that is the caller's to say. */
	timeoutMs?: number,
) => Promise<{ status: number; text: string }>;

/** A plan to rent: what cloud offers lists. */
export interface CloudPlan {
	id: string;
	cpuModel: string;
	cores: number;
	threads: number;
	ramMib: number;
	/** Such as 2x960GB NVMe. */
	disks: string;
	hourlyUsd: number;
	/** The regions it can be rented in now. */
	regions: string[];
	/**
	 * Why it can't be a cloud node in those regions, or "" if it can. A plan
	 * that can in some regions only is listed twice, once for each kind.
	 */
	unfit: string;
}

/** A server as the provider has it. */
export interface CloudInstance {
	id: string;
	region: string;
	/** The provider's own word for its state, as shown to people. */
	status: string;
	/** Whether the provider has finished making it. */
	installed: boolean;
	/** Whether it has ended for good, and costs nothing, though the provider still lists it. */
	gone: boolean;
	mainIp: string;
	/** What people see it as, who may change it. */
	label: string;
	/** The orderId it was made with, which nothing changes; "" from a provider that does not keep it. */
	orderId: string;
}

export interface CreateInstanceSpec {
	plan: string;
	region: string;
	hostname: string;
	label: string;
	/** The first-boot script, which cloud-init runs. */
	userData: string;
	/** What list finds it by: this cluster's servers. */
	tag: string;
	/** Unique to this order: asking twice with it never makes two servers. */
	orderId: string;
}

/** A provider of servers cloud nodes run on. */
export interface CloudProvider {
	/** Plans to rent, in region or in any. */
	offers(region: string): Promise<CloudPlan[]>;
	/** Each region's city, by its code. */
	regionNames(): Promise<Record<string, string>>;
	/** Throws unless its credentials can do what cloud nodes tagged tag need. Rents nothing. */
	verify(tag: string): Promise<void>;
	/**
	 * Orders a server. An error that is retryable leaves open whether there
	 * is one; any other means there is none.
	 */
	create(spec: CreateInstanceSpec): Promise<CloudInstance>;
	/** The regions list asks one at a time; none when one call lists them all. */
	readonly regions: readonly string[];
	/** Every server tagged tag in region, one of regions; or everywhere, as "", when there are none. */
	list(tag: string, region: string): Promise<CloudInstance[]>;
	/**
	 * The server an order made, whatever has become of its tags; null when
	 * there is none, or the provider keeps no order IDs.
	 */
	findOrder(orderId: string, region: string): Promise<CloudInstance | null>;
	/** Deletes the server. Whether the provider knows of none such: one already gone is fine. */
	destroy(server: { id: string; region: string }): Promise<boolean>;
}

/** How long a provider may take to answer one call. */
const DIRECT_TIMEOUT_MS = 20_000;

/** A CloudFetch from the controller itself. */
export const directFetch: CloudFetch = async (
	method,
	url,
	headers,
	body,
	timeoutMs = DIRECT_TIMEOUT_MS,
) => {
	const init: RequestInit = {
		method,
		headers,
		body,
		redirect: "manual",
		signal: AbortSignal.timeout(timeoutMs),
	};
	const res = await fetch(url, init);
	return { status: res.status, text: await res.text() };
};
