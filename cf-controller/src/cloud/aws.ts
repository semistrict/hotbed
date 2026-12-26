// AWS's API, the part cloud nodes use: the EC2 types whose CPU is cladefs's
// production's (Xeon 6, Granite Rapids), their prices and the account's limit
// on them, and making, listing and deleting instances. Metal has /dev/kvm; a
// VM has it with nested virtualization, turned on as it is launched.
//
// EC2 answers its own Query protocol in XML; Pricing and Service Quotas
// answer JSON. Every call is signed (SigV4) and goes out from the controller
// itself.
import { AwsClient } from "aws4fetch";
import { XMLParser } from "fast-xml-parser";
import { ErrorCode, HotbedError, hotbedError } from "../errors.ts";
import { envGet, parseEnv } from "./cladefs-secrets.ts";
import type {
	CloudFetch,
	CloudInstance,
	CloudPlan,
	CloudProvider,
	CreateInstanceSpec,
} from "./provider.ts";

/**
 * The regions cloud nodes may be in. Every sweep lists each: a server made
 * where no sweep looks would never be deleted, so a region is added here, and
 * to the access key's policy (scripts/setup-aws-cloud.sh), before it is used.
 */
export const AWS_REGIONS: Record<string, string> = {
	"us-east-1": "N. Virginia",
	"us-east-2": "Ohio",
	"us-west-2": "Oregon",
};

/**
 * The types cloud nodes may be, all with local NVMe disks for cells (so none
 * of m8i, r8i or c8i, the same CPU with network disks alone). The
 * access key's policy allows these alone, which bounds what a leaked key or a
 * bug can cost.
 */
export const AWS_PLANS = [
	"r8id.2xlarge",
	"r8id.4xlarge",
	"r8id.8xlarge",
	"c8id.metal-48xl",
	"r8id.metal-48xl",
] as const;

/** The instance tag naming the cluster a server is of: what sweeps and the key's policy go by. */
export const AWS_CLUSTER_TAG = "hotbed";

/** Canonical's newest Ubuntu 24.04 image, which EC2 looks up as it launches. */
const UBUNTU_2404_IMAGE =
	"resolve:ssm:/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id";
/** The OS's disk: room for packages, images and logs; cells go on the NVMe disks. */
const ROOT_DISK_GB = 64;
/** EC2 refuses more user data than this, before base64. */
export const AWS_USER_DATA_MAX_BYTES = 16_384;
/** "Running On-Demand Standard (A, C, D, H, I, M, R, T, Z) instances", in vCPUs. */
const VCPU_QUOTA = "L-1216C47A";
const EC2_API_VERSION = "2016-11-15";
/** Tries of a call EC2 did not clearly refuse. An order is safe to repeat: its ClientToken makes one server. */
const ATTEMPTS = 4;
const RETRY_BASE_MS = 500;
/**
 * How long one try may take, and one call with all of its tries: a sweep
 * lists a region and then deletes there, both within the 45s one step of the
 * maintenance alarm has (controller-do.ts), whoever does not answer.
 */
const TRY_TIMEOUT_MS = 8_000;
export const AWS_CALL_BUDGET_MS = 20_000;

/** EC2 made nothing, though it answers some of these as server errors. */
const REFUSED_CODES = new Set([
	"InsufficientInstanceCapacity",
	"InsufficientHostCapacity",
	"InsufficientFreeAddressesInSubnet",
	"Unsupported",
]);

export interface AwsCredentials {
	accessKeyId: string;
	secretAccessKey: string;
}

/** The aws cloud secret's credentials: AWS_ACCESS_KEY_ID= and AWS_SECRET_ACCESS_KEY= lines. */
export function parseAwsCredentials(secret: string): AwsCredentials {
	const invalid = (why: string) =>
		hotbedError(ErrorCode.InvalidArgs, `the aws secret ${why}`).withSuggestion(
			"give it AWS_ACCESS_KEY_ID=... and AWS_SECRET_ACCESS_KEY=... lines (scripts/setup-aws-cloud.sh makes them)",
		);
	let env;
	try {
		env = parseEnv(secret);
	} catch {
		// Not the line itself: it may be the key.
		throw invalid("is no KEY=VALUE lines");
	}
	const accessKeyId = envGet(env, "AWS_ACCESS_KEY_ID");
	const secretAccessKey = envGet(env, "AWS_SECRET_ACCESS_KEY");
	if (!accessKeyId) throw invalid("sets no AWS_ACCESS_KEY_ID");
	if (!secretAccessKey) throw invalid("sets no AWS_SECRET_ACCESS_KEY");
	return { accessKeyId, secretAccessKey };
}

/** An error AWS answered, by its code. */
class AwsError extends HotbedError {
	awsCode = "";
}

/** EC2's lists are <item>s, a lone one no different from many. */
const xml = new XMLParser({
	ignoreAttributes: true,
	parseTagValue: false,
	isArray: (name) => name === "item",
});

type XmlNode = { [name: string]: XmlNode | XmlNode[] | string | undefined };

function child(n: XmlNode | undefined, name: string): XmlNode | undefined {
	const v = n?.[name];
	return typeof v === "object" && !Array.isArray(v) ? v : undefined;
}

function items(n: XmlNode | undefined, name: string): XmlNode[] {
	const v = child(n, name)?.item;
	return Array.isArray(v) ? v.filter((x): x is XmlNode => typeof x === "object") : [];
}

function strings(n: XmlNode | undefined, name: string): string[] {
	const v = child(n, name)?.item;
	return Array.isArray(v) ? (v as unknown[]).filter((x): x is string => typeof x === "string") : [];
}

function text(n: XmlNode | undefined, name: string): string {
	const v = n?.[name];
	return typeof v === "string" ? v : "";
}

async function gzipBase64(s: string): Promise<{ bytes: number; base64: string }> {
	const zipped = new Response(s).body!.pipeThrough(new CompressionStream("gzip"));
	const raw = new Uint8Array(await new Response(zipped).arrayBuffer());
	let bin = "";
	for (const b of raw) bin += String.fromCharCode(b);
	return { bytes: raw.length, base64: btoa(bin) };
}

interface InstanceType {
	id: string;
	metal: boolean;
	nested: boolean;
	cores: number;
	threads: number;
	ramMib: number;
	disks: string;
	hasDisks: boolean;
}

/** Where each service answers; a test's fake answers for all at one address. */
export type AwsEndpoint = (service: string, region: string) => string;

const awsEndpoint: AwsEndpoint = (service, region) => `https://${service}.${region}.amazonaws.com/`;

/** The region asked for prices: it has every region's. */
const PRICING_REGION = "us-east-1";

/** The time tries are spaced and cut short by. */
export interface AwsClock {
	now(): number;
	sleep(ms: number): Promise<void>;
}

export class AwsProvider implements CloudProvider {
	private readonly signer: AwsClient;

	constructor(
		credentials: AwsCredentials,
		private readonly fetchVia: CloudFetch,
		private readonly endpoint: AwsEndpoint = awsEndpoint,
		private readonly clock: AwsClock = {
			now: () => Date.now(),
			sleep: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
		},
	) {
		this.signer = new AwsClient({ ...credentials, retries: 0 });
	}

	// ---- calls --------------------------------------------------------------

	/** Signs and sends one POST, again when AWS did not clearly answer it. */
	private async post(
		what: string,
		service: string,
		region: string,
		signingName: string,
		headers: Record<string, string>,
		body: string,
		errorOf: (body: string) => { code: string; message: string },
	): Promise<string> {
		const url = this.endpoint(service, region);
		// Whether an earlier try may have been acted on: then even a refusal
		// now leaves open whether an order made a server.
		let unsure = false;
		const giveUpAt = this.clock.now() + AWS_CALL_BUDGET_MS;
		for (let attempt = 1; ; attempt++) {
			const signed = await this.signer.sign(url, {
				method: "POST",
				headers,
				body,
				aws: { service: signingName, region },
			});
			let err: AwsError;
			try {
				const res = await this.fetchVia(
					"POST",
					url,
					Object.fromEntries(signed.headers),
					body,
					Math.min(TRY_TIMEOUT_MS, giveUpAt - this.clock.now()),
				);
				if (res.status >= 200 && res.status < 300) return res.text;
				err = this.refusal(`aws ${what} in ${region}`, res.status, errorOf(res.text));
			} catch (cause) {
				err = new AwsError(
					ErrorCode.ProviderFailed,
					`aws ${what} in ${region}: ${cause instanceof Error ? cause.message : String(cause)}`,
					{ retryable: true },
				);
			}
			if (!err.retryable) {
				err.retryable = unsure;
				throw err;
			}
			const pauseMs = RETRY_BASE_MS * 2 ** (attempt - 1);
			if (attempt === ATTEMPTS || this.clock.now() + pauseMs >= giveUpAt) throw err;
			unsure = true;
			await this.clock.sleep(pauseMs);
		}
	}

	private refusal(
		what: string,
		status: number,
		{ code, message }: { code: string; message: string },
	): AwsError {
		const denied =
			status === 401 ||
			status === 403 ||
			code === "UnauthorizedOperation" ||
			code === "AuthFailure" ||
			code === "AccessDeniedException" ||
			code === "UnrecognizedClientException" ||
			code === "InvalidClientTokenId" ||
			code === "InvalidSignatureException" ||
			code === "SignatureDoesNotMatch" ||
			code === "ExpiredTokenException";
		const throttled = code === "RequestLimitExceeded" || /Throttl/.test(code) || status === 429;
		const err = new AwsError(
			denied ? ErrorCode.NotAuthorized : ErrorCode.ProviderFailed,
			`${what}: ${code || status} ${message}`.trim(),
			{ retryable: !REFUSED_CODES.has(code) && (throttled || status >= 500) },
		);
		err.awsCode = code;
		if (denied) {
			err.withSuggestion(
				"check the aws secret (hotbed cloud secrets) and its access key's policy: scripts/setup-aws-cloud.sh sets both",
			);
		} else if (code === "VcpuLimitExceeded") {
			err.withSuggestion(
				"raise the account's EC2 limit on Running On-Demand Standard instances there, or use another region",
			);
		} else if (code === "VPCIdNotSpecified") {
			err.withSuggestion(
				"make the region's default network: aws ec2 create-default-vpc --region ...",
			);
		}
		return err;
	}

	/** One of EC2's calls: its parameters as a form, its answer as XML. */
	private async ec2(
		region: string,
		action: string,
		params: Record<string, string>,
	): Promise<XmlNode> {
		const body = new URLSearchParams({
			Action: action,
			Version: EC2_API_VERSION,
			...params,
		}).toString();
		const answer = await this.post(
			action,
			"ec2",
			region,
			"ec2",
			{ "Content-Type": "application/x-www-form-urlencoded; charset=utf-8" },
			body,
			(raw) => {
				try {
					const e = child(child(child(xml.parse(raw) as XmlNode, "Response"), "Errors"), "Error");
					return { code: text(e, "Code"), message: text(e, "Message") };
				} catch {
					return { code: "", message: raw.trim().slice(0, 500) };
				}
			},
		);
		const root = child(xml.parse(answer) as XmlNode, `${action}Response`);
		if (!root) {
			throw hotbedError(
				ErrorCode.ProviderFailed,
				`aws ${action} in ${region} answered no ${action}Response`,
				{ retryable: true },
			);
		}
		return root;
	}

	/** Every page of one of EC2's lists. */
	private async ec2Pages(
		region: string,
		action: string,
		params: Record<string, string>,
	): Promise<XmlNode[]> {
		const pages: XmlNode[] = [];
		let token = "";
		for (let page = 0; page < 100; page++) {
			const r = await this.ec2(region, action, {
				...params,
				...(token ? { NextToken: token } : {}),
			});
			pages.push(r);
			token = text(r, "nextToken");
			if (!token) return pages;
		}
		throw hotbedError(ErrorCode.ProviderFailed, `aws ${action} in ${region} has over 100 pages`);
	}

	/** One call of a service that speaks JSON. */
	private async json<T>(
		service: string,
		region: string,
		signingName: string,
		target: string,
		input: unknown,
	): Promise<T> {
		const answer = await this.post(
			target.split(".")[1] ?? target,
			service,
			region,
			signingName,
			{ "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": target },
			JSON.stringify(input),
			(raw) => {
				try {
					const e = JSON.parse(raw) as { __type?: string; message?: string; Message?: string };
					return {
						code: (e.__type ?? "").split("#").pop() ?? "",
						message: e.message ?? e.Message ?? "",
					};
				} catch {
					return { code: "", message: raw.trim().slice(0, 500) };
				}
			},
		);
		return JSON.parse(answer) as T;
	}

	// ---- offers -------------------------------------------------------------

	private async instanceTypes(region: string): Promise<InstanceType[]> {
		// By name: a filter is applied page by page, through all of AWS's types.
		const pages = await this.ec2Pages(
			region,
			"DescribeInstanceTypes",
			Object.fromEntries(AWS_PLANS.map((p, i) => [`InstanceType.${i + 1}`, p])),
		);
		return pages
			.flatMap((r) => items(r, "instanceTypeSet"))
			.map((t) => {
				const vcpu = child(t, "vCpuInfo");
				const disks = items(child(t, "instanceStorageInfo"), "disks");
				return {
					id: text(t, "instanceType"),
					metal: text(t, "bareMetal") === "true",
					nested: strings(child(t, "processorInfo"), "supportedFeatures").includes(
						"nested-virtualization",
					),
					cores: Number(text(vcpu, "defaultCores")),
					threads: Number(text(vcpu, "defaultVCpus")),
					ramMib: Number(text(child(t, "memoryInfo"), "sizeInMiB")),
					disks: disks.map((d) => `${text(d, "count")}x${text(d, "sizeInGB")}GB NVMe`).join(" + "),
					hasDisks: disks.length > 0,
				};
			});
	}

	/** Each plan's hourly price and CPU, by "plan region". */
	private async prices(
		regions: readonly string[],
	): Promise<Map<string, { hourlyUsd: number; cpuModel: string }>> {
		const out = new Map<string, { hourlyUsd: number; cpuModel: string }>();
		const is = (Field: string, Value: string) => ({ Type: "TERM_MATCH", Field, Value });
		let next = "";
		do {
			const r = await this.json<{ PriceList?: string[]; NextToken?: string }>(
				"api.pricing",
				PRICING_REGION,
				"pricing",
				"AWSPriceListService.GetProducts",
				{
					ServiceCode: "AmazonEC2",
					FormatVersion: "aws_v1",
					Filters: [
						{ Type: "ANY_OF", Field: "instanceType", Value: AWS_PLANS.join(",") },
						{ Type: "ANY_OF", Field: "regionCode", Value: regions.join(",") },
						is("operatingSystem", "Linux"),
						is("tenancy", "Shared"),
						is("preInstalledSw", "NA"),
						is("capacitystatus", "Used"),
						is("marketoption", "OnDemand"),
					],
					...(next ? { NextToken: next } : {}),
				},
			);
			for (const raw of r.PriceList ?? []) {
				const p = JSON.parse(raw) as {
					product: { attributes: Record<string, string> };
					terms: {
						OnDemand?: Record<
							string,
							{ priceDimensions: Record<string, { unit: string; pricePerUnit: { USD?: string } }> }
						>;
					};
				};
				const a = p.product.attributes;
				const hourly = Object.values(p.terms.OnDemand ?? {})
					.flatMap((t) => Object.values(t.priceDimensions))
					.find((d) => d.unit === "Hrs");
				const usd = Number(hourly?.pricePerUnit.USD);
				if (!(usd > 0)) continue;
				out.set(`${a.instanceType} ${a.regionCode}`, {
					hourlyUsd: usd,
					cpuModel: cpuName(a.physicalProcessor ?? ""),
				});
			}
			next = r.NextToken ?? "";
		} while (next);
		return out;
	}

	/** How many vCPUs of these types the account may run at once in region. */
	private async vcpuLimit(region: string): Promise<number> {
		const ask = (action: string) =>
			this.json<{ Quota?: { Value?: number } }>(
				"servicequotas",
				region,
				"servicequotas",
				`ServiceQuotasV20190624.${action}`,
				{ ServiceCode: "ec2", QuotaCode: VCPU_QUOTA },
			);
		let value: number | undefined;
		try {
			value = (await ask("GetServiceQuota")).Quota?.Value;
		} catch (err) {
			// An account that never had its own limit has AWS's default.
			if (!(err instanceof AwsError) || err.awsCode !== "NoSuchResourceException") throw err;
			value = (await ask("GetAWSDefaultServiceQuota")).Quota?.Value;
		}
		if (value === undefined) {
			throw hotbedError(
				ErrorCode.ProviderFailed,
				`aws names no limit on vCPUs in ${region} (quota ${VCPU_QUOTA})`,
			);
		}
		return value;
	}

	private async hasDefaultNetwork(region: string): Promise<boolean> {
		const r = await this.ec2(region, "DescribeVpcs", {
			"Filter.1.Name": "is-default",
			"Filter.1.Value.1": "true",
		});
		return items(r, "vpcSet").length > 0;
	}

	async offers(region: string): Promise<CloudPlan[]> {
		const regions = region
			? Object.hasOwn(AWS_REGIONS, region)
				? [region]
				: []
			: Object.keys(AWS_REGIONS);
		if (regions.length === 0) return [];
		const [prices, ...perRegion] = await Promise.all([
			this.prices(regions),
			...regions.map(async (r) => {
				const [types, limit, network] = await Promise.all([
					this.instanceTypes(r),
					this.vcpuLimit(r),
					this.hasDefaultNetwork(r),
				]);
				return { region: r, types, limit, network };
			}),
		]);
		// A plan is one entry for the regions it is alike in, price and all.
		const out = new Map<string, CloudPlan>();
		for (const { region: r, types, limit, network } of perRegion) {
			for (const t of types) {
				const price = prices.get(`${t.id} ${r}`);
				const unfit = !price
					? "AWS lists no price for it, so what it costs can't be told"
					: !t.metal && !t.nested
						? "it is a VM without nested virtualization, so it has no /dev/kvm"
						: !t.hasDisks
							? "it has no local disk for cells"
							: !network
								? `the account has no default network there (aws ec2 create-default-vpc --region ${r})`
								: t.threads > limit
									? `it has ${t.threads} vCPUs, and the account may run ${limit} there`
									: "";
				const plan: CloudPlan = {
					id: t.id,
					cpuModel: price?.cpuModel ?? "Intel",
					cores: t.cores,
					threads: t.threads,
					ramMib: t.ramMib,
					disks: t.disks,
					hourlyUsd: price?.hourlyUsd ?? 0,
					regions: [r],
					unfit,
				};
				const key = JSON.stringify([plan.id, plan.hourlyUsd, unfit]);
				const same = out.get(key);
				if (same) same.regions.push(r);
				else out.set(key, plan);
			}
		}
		return [...out.values()].sort((a, b) => a.hourlyUsd - b.hourlyUsd || a.id.localeCompare(b.id));
	}

	async regionNames(): Promise<Record<string, string>> {
		return { ...AWS_REGIONS };
	}

	// ---- instances ----------------------------------------------------------

	private async launchParams(spec: CreateInstanceSpec): Promise<Record<string, string>> {
		// The script alone is over EC2's limit; cloud-init unpacks gzip.
		const script = await gzipBase64(spec.userData);
		if (script.bytes > AWS_USER_DATA_MAX_BYTES) {
			throw hotbedError(
				ErrorCode.Internal,
				`the first-boot script is ${script.bytes} bytes compressed; EC2 takes ${AWS_USER_DATA_MAX_BYTES}`,
			);
		}
		const params: Record<string, string> = {
			ImageId: UBUNTU_2404_IMAGE,
			InstanceType: spec.plan,
			MinCount: "1",
			MaxCount: "1",
			ClientToken: spec.orderId,
			UserData: script.base64,
			// Its own timer shuts it down if the controller can't delete it.
			InstanceInitiatedShutdownBehavior: "terminate",
			"BlockDeviceMapping.1.DeviceName": "/dev/sda1",
			"BlockDeviceMapping.1.Ebs.VolumeSize": String(ROOT_DISK_GB),
			"BlockDeviceMapping.1.Ebs.VolumeType": "gp3",
			"BlockDeviceMapping.1.Ebs.DeleteOnTermination": "true",
			// One hop: a workspace VM's packets, forwarded, never reach it.
			"MetadataOptions.HttpEndpoint": "enabled",
			"MetadataOptions.HttpTokens": "required",
			"MetadataOptions.HttpPutResponseHopLimit": "1",
			...(isMetal(spec.plan) ? {} : { "CpuOptions.NestedVirtualization": "enabled" }),
		};
		["instance", "volume"].forEach((type, i) => {
			const at = `TagSpecification.${i + 1}`;
			params[`${at}.ResourceType`] = type;
			params[`${at}.Tag.1.Key`] = "Name";
			params[`${at}.Tag.1.Value`] = spec.label;
			params[`${at}.Tag.2.Key`] = AWS_CLUSTER_TAG;
			params[`${at}.Tag.2.Value`] = spec.tag;
		});
		return params;
	}

	async create(spec: CreateInstanceSpec): Promise<CloudInstance> {
		const r = await this.ec2(spec.region, "RunInstances", await this.launchParams(spec));
		const made = items(r, "instancesSet")[0];
		if (!made || !text(made, "instanceId")) {
			// Whether it made one is unknown: the reconciler looks for it by its label.
			throw hotbedError(ErrorCode.ProviderFailed, "aws took the order but named no server", {
				retryable: true,
			});
		}
		return toInstance(made, spec.region);
	}

	/**
	 * Reads every region as offers and sweeps do, and has EC2 check an order
	 * without making it (DryRun), as the key's policy allows only orders
	 * tagged as this cluster's.
	 */
	async verify(tag: string): Promise<void> {
		await Promise.all([
			this.offers(""),
			...this.regions.map((region) => this.list(tag, region)),
			...this.regions.map(async (region) => {
				const order = await this.launchParams({
					plan: AWS_PLANS[0],
					region,
					hostname: "hotbed-verify",
					label: "hotbed verify",
					userData: "#!/bin/sh\n",
					tag,
					orderId: `verify-${region}`,
				});
				try {
					await this.ec2(region, "RunInstances", { ...order, DryRun: "true" });
				} catch (err) {
					// Allowed, or refused for something about the region (offers says
					// what): only a key that may not order is no use.
					if (err instanceof AwsError && err.code !== ErrorCode.NotAuthorized && !err.retryable) {
						return;
					}
					throw err;
				}
			}),
		]);
	}

	readonly regions = Object.keys(AWS_REGIONS);

	/**
	 * Terminated ones too, which stay listed for about an hour: that one has
	 * ended is known from its state, never from its absence.
	 */
	async list(tag: string, region: string): Promise<CloudInstance[]> {
		return this.instances(region, `tag:${AWS_CLUSTER_TAG}`, tag);
	}

	async findOrder(orderId: string, region: string): Promise<CloudInstance | null> {
		return (await this.instances(region, "client-token", orderId))[0] ?? null;
	}

	private async instances(region: string, filter: string, value: string): Promise<CloudInstance[]> {
		const pages = await this.ec2Pages(region, "DescribeInstances", {
			"Filter.1.Name": filter,
			"Filter.1.Value.1": value,
		});
		return pages
			.flatMap((page) => items(page, "reservationSet"))
			.flatMap((r) => items(r, "instancesSet"))
			.map((i) => toInstance(i, region));
	}

	async destroy(server: { id: string; region: string }): Promise<boolean> {
		try {
			await this.ec2(server.region, "TerminateInstances", { "InstanceId.1": server.id });
			return false;
		} catch (err) {
			if (err instanceof AwsError && err.awsCode === "InvalidInstanceID.NotFound") return true;
			throw err;
		}
	}
}

function isMetal(plan: string): boolean {
	return plan.split(".")[1]?.startsWith("metal") ?? false;
}

/** "Intel Xeon Scalable (Granite Rapids)" as Granite Rapids. */
function cpuName(processor: string): string {
	return /\(([^)]+)\)/.exec(processor)?.[1] ?? (processor || "Intel");
}

function toInstance(i: XmlNode, region: string): CloudInstance {
	const status = text(child(i, "instanceState"), "name");
	return {
		id: text(i, "instanceId"),
		region,
		status,
		installed: status !== "pending",
		gone: status === "terminated",
		mainIp: text(i, "ipAddress"),
		label: text(
			items(i, "tagSet").find((t) => text(t, "key") === "Name"),
			"value",
		),
		orderId: text(i, "clientToken"),
	};
}
