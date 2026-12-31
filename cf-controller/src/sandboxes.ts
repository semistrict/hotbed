import { create, fromJsonString } from "@bufbuild/protobuf";
import type { ControllerContext } from "./context.ts";
import {
	SandboxControlSchema,
	SandboxCreateSchema,
	SandboxReplySchema,
	type SandboxControl,
	type SandboxCreate,
} from "./gen/hotbed/v1/hotbed_pb.ts";
import { randomHex } from "./ids.ts";
import { migrationTargetUnfit, chooseMigrationTarget, type ReadonlyNodeView } from "./placement.ts";

export interface SandboxCaller {
	org: string;
	owner: string;
	images: string[];
}
export interface SandboxRequest {
	caller: SandboxCaller;
	id: string;
	op: string;
	body: string;
	port: number;
}
export interface SandboxResult {
	status: number;
	state?: string;
	expiresAt?: number;
	route?: { cluster: string; node: string; name: string };
}
type Shape = Pick<SandboxCreate, "image" | "vcpus" | "memoryMiB" | "network" | "ports">;
interface Placement {
	node: string;
	name: string;
	expiresAt: number;
	shape: Shape;
	state: "starting" | "running" | "moving" | "stopping";
	target?: string;
}
const disk = 20n << 30n;

function hasRoom(n: ReadonlyNodeView, s: Shape) {
	const hb = n.hb;
	const ram = hb?.resources?.memoryBytes ?? 0n;
	const used = hb?.usage?.memoryUsedBytes ?? 0n;
	const reserved = hb?.reservedMemoryBytes ?? 0n;
	return (
		!hb?.admission?.holding &&
		(hb?.resources?.cpus ?? 0) >= s.vcpus &&
		(used > reserved ? used : reserved) + (BigInt(s.memoryMiB) << 20n) <= (ram * 95n) / 100n &&
		(hb?.diskRoomBytes ?? hb?.disk?.freeBytes ?? 0n) >= disk
	);
}

function validLease(seconds: number) {
	return seconds >= 120 && seconds <= 3600;
}
function validSpec(c: SandboxCreate) {
	return (
		/^[a-z0-9][a-z0-9._-]{0,63}$/.test(c.image) &&
		c.vcpus >= 1 &&
		c.vcpus <= 32 &&
		c.memoryMiB >= 256 &&
		c.memoryMiB <= 65536 &&
		(c.network === "none" || c.network === "public") &&
		c.ports.length <= 32 &&
		c.ports.every((p) => p > 0 && p <= 65535 && p !== 80) &&
		validLease(c.leaseSeconds)
	);
}

// Serialize lifecycle changes per caller nonce. Never share in-flight DO I/O
// across requests. The durable record excludes environment, command and cell offer.
export class SandboxScheduler {
	private readonly busy = new Set<string>();
	constructor(private readonly ctrl: ControllerContext) {}
	private call(
		node: string,
		operation: string,
		p: Placement,
		extra: Partial<Pick<SandboxControl, "spec" | "move" | "destination" | "peer">> = {},
	) {
		return this.ctrl.tunnel.callUnary(
			node,
			node,
			"/internal/sandbox",
			SandboxControlSchema,
			create(SandboxControlSchema, {
				name: p.name,
				operation,
				expiresAt: BigInt(p.expiresAt),
				...extra,
			}),
			SandboxReplySchema,
			95_000,
		);
	}
	async handle(req: SandboxRequest): Promise<SandboxResult> {
		const { op, id, caller, body, port } = req;
		const key = "sandbox:" + caller.owner + ":" + id;
		const meta = this.ctrl.store.meta;
		const transition = op !== "exec" && op !== "ports";
		if (transition && this.busy.has(key)) return { status: 409 };
		if (transition) this.busy.add(key);
		try {
			const now = this.ctrl.now();
			const raw = meta.get(key);
			let p: Placement | undefined = raw ? JSON.parse(raw) : undefined;
			const save = (record: Placement) => {
				meta.set(key, JSON.stringify(record));
				meta.set("sandbox-exp:" + record.expiresAt + ":" + key, key);
			};
			if (p && p.expiresAt <= now) {
				meta.delete(key);
				p = undefined;
			}
			if (op !== "create" && !p) return { status: op === "stop" ? 204 : 410 };
			if (op === "create" && p) return { status: 409 };
			if (p && !caller.images.includes(p.shape.image)) return { status: 403 };
			if (p && op === "stop") {
				p.state = "stopping";
				save(p);
				for (const node of [p.node, p.target]) {
					if (node && ![204, 410].includes((await this.call(node, "stop", p)).status))
						return { status: 503 };
				}
				meta.delete(key);
				return { status: 204 };
			}
			if (p && p.state !== "running") return { status: 409 };
			if (p && (op === "ports" || op === "exec")) {
				if (op === "ports" && !p.shape.ports.includes(port)) return { status: 403 };
				if (!this.ctrl.tunnel.isConnected(p.node)) return { status: 503 };
				return { status: 200, route: { node: p.node, name: p.name, cluster: this.ctrl.clusterId } };
			}
			let input: SandboxCreate;
			try {
				input = fromJsonString(SandboxCreateSchema, body || "{}");
			} catch {
				return { status: 400 };
			}
			if (!p || op === "migrate") {
				if (!p && (!validSpec(input) || !caller.images.includes(input.image)))
					return { status: 422 };
				const { image, vcpus, memoryMiB, network, ports } = p?.shape ?? input;
				const shape = { image, vcpus, memoryMiB, network, ports };
				const views = this.ctrl.readonlyViews();
				const source = p && views.find((n) => n.node.id === p?.node);
				if (p && (!source?.online || !source.tunnelConnected)) return { status: 503 };
				if (
					p &&
					(!source?.hb?.cladefsPeerAddr ||
						!source.hb.cladefsIncarnation ||
						p.expiresAt - now < 120_000)
				)
					return { status: 422 };
				const opts = {
					sourceNodeId: p?.node ?? "",
					arch: source?.hb?.resources?.arch ?? "",
					os: "linux",
					runtime: "vm",
					live: false,
					requiredCapabilities: ["http-proxy", "sandbox-v1:" + image],
					diskBytes: disk,
					residentBytes: BigInt(memoryMiB) << 20n,
				};
				const compatible = views.filter(
					(n) =>
						n.hb?.resources?.os === "linux" &&
						!migrationTargetUnfit(n, opts) &&
						(!source ||
							(n.hb.cladefsPeerAddr &&
								n.hb.cladefsPeerSite === source.hb?.cladefsPeerSite &&
								n.hb.cladefsIncarnation !== source.hb?.cladefsIncarnation)),
				);
				if (p && !compatible.length) return { status: 422 };
				const fit = compatible.filter((n) => hasRoom(n, shape));
				while (fit.length) {
					const dest = chooseMigrationTarget(fit, opts);
					fit.splice(fit.indexOf(dest), 1);
					const node = dest.node.id;
					if (!p) {
						const proposed: Placement = {
							node,
							name: "sbx-" + randomHex(16),
							shape,
							expiresAt: now + input.leaseSeconds * 1000,
							state: "starting",
						};
						save(proposed);
						const res = await this.call(node, "create", proposed, { spec: input });
						// Only a definitive admission refusal is safe to retry elsewhere.
						if (res.status !== 200) {
							meta.delete(key);
							if (res.status === 503) continue;
							return { status: res.status };
						}
						p = proposed;
					} else {
						const reserve = await this.call(node, "reserve", p, {
							spec: create(SandboxCreateSchema, shape),
						});
						if (reserve.status === 503) continue;
						if (reserve.status !== 200) return { status: reserve.status };
						p.state = "moving";
						p.target = node;
						save(p);
						const offer = await this.call(p.node, "offer", p, {
							destination: dest.hb?.cladefsIncarnation,
						});
						if (offer.status !== 200 || !offer.move) return { status: 502 };
						const got = await this.call(node, "receive", p, {
							move: offer.move,
							peer: source?.hb?.cladefsPeerAddr,
							spec: create(SandboxCreateSchema, {
								...shape,
								env: input.env,
								maintenance: input.maintenance,
							}),
						});
						if (got.status !== 200) return { status: 502 };
						const old = p.node;
						p.node = node;
						delete p.target;
						p.state = "running";
						save(p);
						// The source is already stopped. Its local reaper also finishes the offer
						// if the tunnel disappears after the destination accepted the disk.
						await this.call(old, "stop", p).catch(() => undefined);
					}
					p.state = "running";
					save(p);
					break;
				}
				if (!p || (op === "migrate" && p.node === opts.sourceNodeId)) return { status: 503 };
			} else {
				if (op === "renew" && !validLease(input.leaseSeconds)) return { status: 400 };
				if (op === "renew") {
					p.expiresAt = now + input.leaseSeconds * 1000;
				}
				const res = await this.call(p.node, op, p);
				if (res.status === 410) meta.delete(key);
				if (res.status !== 200) return { status: res.status };
				if (op === "renew") save(p);
			}
			return { status: 200, state: p.state, expiresAt: p.expiresAt };
		} catch {
			return { status: 503 };
		} finally {
			if (transition) this.busy.delete(key);
		}
	}
}
