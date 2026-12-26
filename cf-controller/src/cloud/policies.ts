// How the controller treats each provider's servers: what they are made
// with, how long they may live, and what may run on them.

export type CloudProviderName = "vultr" | "aws";

export interface CloudPolicy {
	name: CloudProviderName;
	/** As a person calls it. */
	title: string;
	/** The cloud secret holding its credentials, and what to call them. */
	secret: string;
	credentials: string;
	secretHelp: string;
	/** Where a missing one comes from. */
	secretSource: string;
	defaultRegion: string;
	/** What cloud create takes when not told: the first of these to be had in its region. */
	preferredPlans: readonly string[];
	/** Its nodes take only the runs that name them: too dear for work any node can do. */
	reserved: boolean;
	/** How long a server may exist when not told; "0" for no limit. */
	defaultMaxLifetime: string;
	/** The most that may be asked for; 0 for no limit, and then "0" may be asked for too. */
	maxLifetimeCapMs: number;
	/**
	 * Whether a server that shuts itself down is deleted, and stops costing:
	 * then its first boot sets a timer to do so soon after its lifetime ends,
	 * for when the controller, or its credentials, are not there to delete it.
	 */
	shutdownDeletes: boolean;
	/** What it bills by. */
	billingStepMs: number;
	/**
	 * Whether a server the provider's list lacks is gone. Where the list runs
	 * behind it is not: a server is gone once listed as ended, or once the
	 * provider, asked to delete it unknownAfterMs or more after its order,
	 * knows of none such.
	 */
	absentIsGone: boolean;
	unknownAfterMs: number;
	/** How long an order whose answer was lost is looked for before it is given up. */
	orderUnconfirmedMs: number;
	/** Whether the disk the OS is on holds cells too, beside the empty ones. */
	cellsOnRootDisk: boolean;
	/** The kernel its first boot installs: 6.9 or newer, for cladefsd's pidfs. */
	kernelPackage: string;
	/**
	 * Whether its workspaces have /dev/kvm (hotbed run --kvm) from the start;
	 * a workspace VM that has it can't be live-migrated.
	 */
	nestedKvm: boolean;
	/** Whether the fleet's cladefs daemons can reach a server at its own address. */
	peerMesh: boolean;
	/** Whether a brief outage of the workers its calls go through is waited out. */
	relayed: boolean;
}

const HOUR_MS = 3_600_000;

export const CLOUD_POLICIES: Record<CloudProviderName, CloudPolicy> = {
	vultr: {
		name: "vultr",
		title: "Vultr",
		secret: "vultr",
		credentials: "Vultr API key",
		secretHelp: "The Vultr API key (my.vultr.com → Account → API), allowed from any IP.",
		secretSource: "Vultr: Account → API",
		defaultRegion: "ewr",
		// The user picked the E-2388G (vbm-8c-132gb-v2) first, but its CPU
		// boots no VM (vultr.ts, unfitCpu).
		preferredPlans: ["vbm-6c-32gb-amd"],
		reserved: false,
		defaultMaxLifetime: "0",
		maxLifetimeCapMs: 0,
		shutdownDeletes: false,
		billingStepMs: HOUR_MS,
		absentIsGone: true,
		unknownAfterMs: 0,
		orderUnconfirmedMs: 15 * 60_000,
		cellsOnRootDisk: true,
		// Upgrades Vultr's Ubuntu 24.04 GA 6.8 kernel to 7.0.
		kernelPackage: "linux-generic-hwe-24.04",
		nestedKvm: false,
		peerMesh: true,
		relayed: true,
	},
	aws: {
		name: "aws",
		title: "AWS",
		secret: "aws",
		credentials: "AWS access key",
		secretHelp:
			"An AWS access key that can do no more than cloud nodes need (scripts/setup-aws-cloud.sh makes one): AWS_ACCESS_KEY_ID= and AWS_SECRET_ACCESS_KEY= lines.",
		secretSource: "scripts/setup-aws-cloud.sh makes one and sets it",
		// Where the default plan can be had. Metal needs us-east-1, the one
		// region whose vCPU limit (260) allows its 192, and that has no default
		// network yet (2026-12-26).
		defaultRegion: "us-east-2",
		preferredPlans: ["r8id.2xlarge"],
		reserved: true,
		// The user's choice, 2026-12-25: metal is $16 an hour.
		defaultMaxLifetime: "4h",
		maxLifetimeCapMs: 24 * HOUR_MS,
		shutdownDeletes: true,
		billingStepMs: 1000,
		// EC2 is eventually consistent, "up to a few minutes" behind.
		absentIsGone: false,
		unknownAfterMs: 15 * 60_000,
		orderUnconfirmedMs: HOUR_MS,
		// Its root is a small network disk: cells go on its NVMe disks alone.
		cellsOnRootDisk: false,
		kernelPackage: "linux-aws",
		// What cladefs rents them for; and nothing moves off a reserved node.
		nestedKvm: true,
		// Its own address is private to its network.
		peerMesh: false,
		relayed: false,
	},
};

export const CLOUD_PROVIDER_NAMES = Object.keys(CLOUD_POLICIES) as CloudProviderName[];

export function isCloudProviderName(name: string): name is CloudProviderName {
	return Object.hasOwn(CLOUD_POLICIES, name);
}
