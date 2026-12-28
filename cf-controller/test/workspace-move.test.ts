import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import type { ControllerContext } from "../src/context.ts";
import { ErrorCode, hotbedError } from "../src/errors.ts";
import {
	CommandState,
	HeartbeatRequestSchema,
	NodeSchema,
	WorkspaceSchema,
	WorkspaceService,
	WorkspaceState,
	type ImportWorkspaceMigrationRequest,
	type PreCopyWorkspaceRequest,
	type Workspace,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";
import { migrateWorkspace, reconcilePendingMigrations } from "../src/services/migration.ts";
import { hasPendingMigrations } from "../src/services/pending-migrations.ts";

/** What becomes of a call: refused before the worker does anything, or done with its answer lost. */
type Failure = "refused" | "answer lost" | "cells received";

/** A worker as far as moves go: internal/worker/migrate.go and migrate_import.go in short. */
class FakeWorker {
	has = false;
	runs = false;
	moving = false;
	/** Its VM has no process. */
	suspended = false;
	/** Whether a suspended VM can go on here. */
	canResume = true;
	online = true;
	failures = new Map<string, Failure>();
	copies: bigint[] = [];

	constructor(
		readonly id: string,
		readonly cluster: Cluster,
	) {}

	private resume(): string {
		if (!this.canResume) return "not this CPU";
		this.suspended = this.moving = false;
		this.runs = true;
		return "";
	}

	do(step: string, req: unknown): object {
		const c = this.cluster;
		switch (step) {
			case "PrepareWorkspaceMigration":
				if (!this.has) throw hotbedError(ErrorCode.NotFound, "no such workspace");
				this.moving = true;
				return { hasLiveVm: true, liveCommands: 1 };
			case "AllowWorkspacePreCopy":
				expect(this.moving).toBe(true);
				return { cells: [{ cell: 7n }] };
			case "PreCopyWorkspace":
				expect((req as PreCopyWorkspaceRequest).sourcePeerAddr).toBe(`${c.other(this).id}:9185`);
				return { copiedBytes: this.copies.shift() ?? 0n };
			case "FreezeWorkspaceMigration":
				expect(this.moving).toBe(true);
				this.runs = false;
				this.suspended = true;
				if (c.cells === this.id) c.offered = true;
				return {
					payload: {
						workspace: { id: "ws" },
						commands: [{ command: { id: "c", workspaceId: "ws", state: CommandState.RUNNING } }],
						cells: [{ cell: 7n, moved: c.cells !== this.id }],
						vm: {},
					},
				};
			case "ImportWorkspaceMigration": {
				const { payload } = req as ImportWorkspaceMigrationRequest;
				if (!this.has) {
					if (c.offered) {
						c.offered = false;
						c.cells = this.id;
					}
					if (c.cells !== this.id) throw hotbedError(ErrorCode.Internal, "the offer has ended");
					if (this.failures.get(step) === "cells received") {
						this.failures.delete(step);
						throw hotbedError(ErrorCode.Internal, "could not record it");
					}
					this.has = this.moving = this.suspended = true;
				}
				const resumeError = this.suspended ? this.resume() : "";
				return {
					workspace: c.workspace(this.id),
					commands: payload!.commands.map((mc) => mc.command!),
					resumeError,
				};
			}
			case "AbortWorkspaceMigration":
				if (!this.has || !this.moving) return { moved: false };
				if (c.cells !== this.id) return { moved: true };
				c.offered = false;
				if (this.suspended && this.resume()) {
					c.lost = true;
					this.suspended = this.moving = false;
				}
				this.moving = false;
				return { moved: false };
			case "FinalizeWorkspaceMigration":
				if (this.has && c.cells === this.id)
					throw hotbedError(ErrorCode.Conflict, "it did not move");
				this.has = this.moving = this.suspended = false;
				return {};
			case "GetWorkspace":
				if (!this.has) throw hotbedError(ErrorCode.NotFound, "no such workspace");
				return c.workspace(this.id);
			case "ListCommands":
				return { commands: [] };
		}
		throw new Error(`unexpected ${step}`);
	}
}

/** Two workers and a controller, with workspace "ws" running on the first. */
class Cluster {
	readonly src = new FakeWorker("src", this);
	readonly dst = new FakeWorker("dst", this);
	/** Who has the workspace's cells, and whether they are offered to the other. */
	cells = "src";
	offered = false;
	/** What ran in it was given up. */
	lost = false;
	/** Where the controller has the workspace. */
	owner = "src";
	readonly steps: string[] = [];
	private readonly meta = new Map<string, string>();
	private token = 1n;
	readonly ctrl: ControllerContext;

	constructor() {
		this.src.has = this.src.runs = true;
		const workers = { src: this.src, dst: this.dst };
		const hb = (id: string) =>
			create(HeartbeatRequestSchema, {
				cladefsIncarnation: id === "src" ? 1n : 2n,
				cladefsPeerAddr: `${id}:9185`,
				cladefsPeerSite: "home",
				resources: { arch: "amd64", runtimes: ["vm"], capabilities: ["move", "move-running"] },
			});
		this.ctrl = {
			now: () => Date.now(),
			waitUntil: () => {},
			activeMigrations: new Set<string>(),
			activeMigrationPromises: new Map<string, Promise<void>>(),
			beginMigrationCutover: () => () => {},
			nodeChanges: { wake: () => {} },
			capacityChanges: { wake: () => {} },
			workers: { appendEvents: () => Promise.resolve() },
			readonlyViews: () =>
				Object.values(workers).map((w) => ({
					node: create(NodeSchema, { id: w.id, hostname: w.id }),
					hb: hb(w.id),
					online: w.online,
					bases: [],
					workspaces: this.owner === w.id ? [this.workspace(w.id)] : [],
					commands:
						this.owner === w.id
							? [{ id: "c", workspaceId: "ws", state: CommandState.RUNNING }]
							: [],
				})),
			store: {
				meta: {
					get: (k: string) => this.meta.get(k) ?? null,
					set: (k: string, v: string) => this.meta.set(k, v),
					delete: (k: string) => this.meta.delete(k),
				},
				workspaces: {
					get: () => ({ id: "ws", node: this.owner, session: "s", released: false }),
				},
				sessions: { touch: () => {} },
				cladefs: { nextFencingToken: () => this.token++ },
				fleet: { tryGetActive: (id: string) => ({ node: { id }, hb: hb(id) }) },
				daemonLogs: { log: () => {} },
				nodeState: {
					migrateWorkspaceState: (_ws: string, from: string, to: string) => {
						expect(from).toBe(this.owner);
						this.owner = to;
					},
				},
			},
			tunnel: {
				isConnected: (id: "src" | "dst") => workers[id].online,
				callUnary: async (
					id: "src" | "dst",
					_host: string,
					procedure: string,
					...rest: unknown[]
				) => {
					const [, req, output] = rest;
					const step = procedure.slice(`/${WorkspaceService.typeName}/`.length);
					const w = workers[id];
					this.steps.push(`${id} ${step}`);
					if (!w.online) throw hotbedError(ErrorCode.WorkerUnreachable, `${id} is away`);
					const failure = w.failures.get(step);
					if (failure === "refused") {
						w.failures.delete(step);
						throw hotbedError(ErrorCode.Internal, `${step} refused`);
					}
					const res = w.do(step, req);
					if (failure === "answer lost") {
						w.failures.delete(step);
						throw hotbedError(ErrorCode.WorkerUnreachable, `${step}'s answer was lost`);
					}
					return create(
						output as typeof WorkspaceSchema,
						res as MessageInitShape<typeof WorkspaceSchema>,
					);
				},
			},
		} as unknown as ControllerContext;
	}

	other(w: FakeWorker): FakeWorker {
		return w === this.src ? this.dst : this.src;
	}

	workspace(at: string): Workspace {
		return create(WorkspaceSchema, {
			id: "ws",
			sessionId: "s",
			nodeId: at,
			runtime: "vm",
			state: WorkspaceState.ACTIVE,
		});
	}

	move() {
		return migrateWorkspace(this.ctrl, "ws", { targetNode: this.owner === "src" ? "dst" : "src" });
	}

	/** Fails the test unless the workspace is on node `at` alone, for the controller too. */
	expectAt(at: string): void {
		const nodes = [this.src, this.dst];
		expect(nodes.filter((w) => w.has).map((w) => w.id)).toEqual([at]);
		expect(nodes.filter((w) => w.suspended || w.moving)).toEqual([]);
		expect([this.cells, this.offered, this.owner]).toEqual([at, false, at]);
		expect(nodes.filter((w) => w.runs).map((w) => w.id)).toEqual(this.lost ? [] : [at]);
		expect(hasPendingMigrations(this.ctrl.store.meta)).toBe(false);
		expect(this.ctrl.activeMigrations.size).toBe(0);
	}
}

describe("moving a workspace", () => {
	it("copies what changes of it again until little does, and moves it there and back", async () => {
		const c = new Cluster();
		c.dst.copies = [8n << 30n, 200n << 20n, 10n << 20n];
		const res = await c.move();
		expect([res.sourceNode, res.targetNode, res.live, res.commandsMoved]).toEqual([
			"src",
			"dst",
			true,
			1,
		]);
		c.expectAt("dst");
		const copy = ["src AllowWorkspacePreCopy", "dst PreCopyWorkspace"];
		expect(c.steps).toEqual([
			"src PrepareWorkspaceMigration",
			...copy,
			...copy,
			...copy,
			"src FreezeWorkspaceMigration",
			"dst ImportWorkspaceMigration",
			"src FinalizeWorkspaceMigration",
		]);
		await c.move();
		c.expectAt("src");
	});

	it("does not wait for ever for a VM that writes as fast as it is copied", async () => {
		const c = new Cluster();
		c.dst.copies = Array.from({ length: 20 }, () => 8n << 30n);
		await c.move();
		expect(c.steps.filter((s) => s === "dst PreCopyWorkspace")).toHaveLength(3);
		c.expectAt("dst");
	});

	// Whatever step fails, and whether the worker did it or not, the workspace
	// is to go on on one node, which the controller knows.
	const steps: [string, "src" | "dst"][] = [
		["PrepareWorkspaceMigration", "src"],
		["AllowWorkspacePreCopy", "src"],
		["PreCopyWorkspace", "dst"],
		["FreezeWorkspaceMigration", "src"],
		["ImportWorkspaceMigration", "dst"],
		["FinalizeWorkspaceMigration", "src"],
	];
	const failures: [string, "src" | "dst", Failure][] = steps.flatMap(([step, at]) =>
		(["refused", "answer lost"] as const).map((f): [string, "src" | "dst", Failure] => [
			step,
			at,
			f,
		]),
	);
	failures.push(["ImportWorkspaceMigration", "dst", "cells received"]);
	/** Whether the target has the cells once `step` failed so. */
	const moves = (step: string, failure: Failure) =>
		step === "FinalizeWorkspaceMigration" ||
		(step === "ImportWorkspaceMigration" && failure !== "refused");

	for (const [step, at, failure] of failures) {
		it(`leaves one workspace if ${step} fails: ${failure}`, async () => {
			const c = new Cluster();
			c[at].failures.set(step, failure);
			const moved = moves(step, failure);
			if (moved) await c.move();
			else await expect(c.move()).rejects.toThrow(step);
			await reconcilePendingMigrations(c.ctrl);
			c.expectAt(moved ? "dst" : "src");
		});

		it(`and if AbortWorkspaceMigration then fails too: ${step}, ${failure}`, async () => {
			for (const abort of ["refused", "answer lost"] as const) {
				const c = new Cluster();
				c[at].failures.set(step, failure);
				c.src.failures.set("AbortWorkspaceMigration", abort);
				await c.move().catch(() => {});
				await reconcilePendingMigrations(c.ctrl);
				c.expectAt(moves(step, failure) ? "dst" : "src");
			}
		});
	}

	it("finishes a move that got under way as soon as its nodes answer again", async () => {
		const c = new Cluster();
		c.dst.failures.set("ImportWorkspaceMigration", "cells received");
		c.src.failures.set("FreezeWorkspaceMigration", "answer lost");
		await expect(c.move()).rejects.toThrow("FreezeWorkspaceMigration");
		c.expectAt("src");

		// The target takes the cells and is gone before it says so.
		const importing = c.dst.do.bind(c.dst);
		c.dst.do = (step, req) => {
			if (step === "ImportWorkspaceMigration") c.dst.online = false;
			return importing(step, req);
		};
		await expect(c.move()).rejects.toThrow("could not record it");
		expect(hasPendingMigrations(c.ctrl.store.meta)).toBe(true);
		await reconcilePendingMigrations(c.ctrl);
		expect([c.cells, c.owner]).toEqual(["dst", "src"]);
		// Nor does another move begin until it is over.
		await expect(c.move()).rejects.toThrow(/last move of workspace ws, from src, is not over yet/);
		c.dst.do = importing;
		c.dst.online = true;
		await reconcilePendingMigrations(c.ctrl);
		c.expectAt("dst");
	});

	it("takes the target's word that it has the workspace if the source is gone", async () => {
		const c = new Cluster();
		c.dst.failures.set("ImportWorkspaceMigration", "answer lost");
		const importing = c.dst.do.bind(c.dst);
		c.dst.do = (step, req) => {
			if (step === "ImportWorkspaceMigration") c.src.online = false;
			return importing(step, req);
		};
		await c.move();
		expect(c.owner).toBe("dst");
		expect(hasPendingMigrations(c.ctrl.store.meta)).toBe(true); // the source has its part yet to remove
		c.src.online = true;
		await reconcilePendingMigrations(c.ctrl);
		c.expectAt("dst");
	});

	it("takes a VM that cannot go on on the target back to where it ran", async () => {
		const c = new Cluster();
		c.dst.canResume = false;
		await expect(c.move()).rejects.toThrow(
			/could not go on on dst \(not this CPU\): it moved back, and goes on on src/,
		);
		c.expectAt("src");
		expect(c.lost).toBe(false);
	});

	it("keeps the files of a workspace whose VM can go on nowhere", async () => {
		for (const back of ["src", "dst"] as const) {
			const c = new Cluster();
			c.dst.canResume = false;
			if (back === "src") {
				// It gets back, and cannot go on there either.
				const freezing = c.src.do.bind(c.src);
				c.src.do = (step, req) => {
					if (step === "FreezeWorkspaceMigration") c.src.canResume = false;
					return freezing(step, req);
				};
			} else {
				c.src.failures.set("PreCopyWorkspace", "refused");
			}
			await expect(c.move()).rejects.toThrow(
				new RegExp(`The workspace is on ${back} with its files, and what ran in it is lost`),
			);
			expect(c.lost).toBe(true);
			c.expectAt(back);
		}
	});
});
