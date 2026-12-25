import type { ControllerEnv } from "../src/controller-do.ts";
import type { ControllerStore } from "../src/store/index.ts";
import { env, runInDurableObject } from "cloudflare:test";
import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import {
	CheckpointSchema,
	CommandSchema,
	CommandState,
	FinishedCommandSchema,
	PushEventsRequestSchema,
	StampSchema,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";

const NOW = 1_700_000_000_000;
const NODE = "node-1";

/** A controller's store with session "sess-1" of project "app", and one node. */
async function withStore(name: string, use: (store: ControllerStore) => void): Promise<void> {
	const ns = (env as unknown as ControllerEnv).CONTROLLER;
	await runInDurableObject(ns.get(ns.idFromName(name)), async (instance) => {
		const store = (instance as unknown as { store: ControllerStore }).store;
		store.fleet.join(NODE, "ubu1", "ramon", NOW);
		store.projects.add("app", [], create(StampSchema, { at: BigInt(NOW) }));
		store.sessions.start("sess-1", "agent", "app", { id: "", url: "" }, NOW);
		use(store);
	});
}

function checkpoint(
	store: ControllerStore,
	epoch: string,
	atMs: number,
	commands: MessageInitShape<typeof CommandSchema>[],
) {
	return store.nodeState.push(
		NODE,
		create(PushEventsRequestSchema, {
			epoch,
			checkpoint: create(CheckpointSchema, { seq: 1n, commands }),
		}),
		atMs,
		new Set(),
	);
}

const run = {
	id: "cmd-1",
	sessionId: "sess-1",
	workspaceId: "ws-1",
	nodeId: NODE,
	argv: "make test",
	kind: "test",
	state: CommandState.RUNNING,
	queuedAt: BigInt(NOW),
	startedAt: BigInt(NOW + 1000),
};

const historyOf = (store: ControllerStore) =>
	store.commands.historyMatching({ project: "", session: "sess-1", match: "" }, 0).items;

describe("a session's history has every command it ran", () => {
	it("keeps a command its worker lost, until the worker's own account of it comes", async () => {
		await withStore("history-lost", (store) => {
			checkpoint(store, "epoch-1", NOW + 2000, [run]);
			expect(historyOf(store)).toEqual([]);

			expect(checkpoint(store, "epoch-2", NOW + 61_000, []).lost).toEqual(["cmd-1"]);
			expect(historyOf(store)).toHaveLength(1);
			expect(historyOf(store)[0]).toMatchObject({
				id: "cmd-1",
				argv: "make test",
				state: CommandState.CANCELLED,
				failure: "lost",
				queuedSeconds: 1,
				seconds: 60,
				endedAt: BigInt(NOW + 61_000),
			});

			const told = create(FinishedCommandSchema, {
				id: "cmd-1",
				sessionId: "sess-1",
				argv: "make test",
				state: CommandState.FAILED,
				exitCode: 2,
				failure: "exit",
				endedAt: BigInt(NOW + 5000),
			});
			expect(store.commands.addHistory(NODE, told)).toBe(true);
			expect(historyOf(store)).toHaveLength(1);
			expect(historyOf(store)[0]).toMatchObject({ exitCode: 2, failure: "exit" });
			// The worker's account stands, whatever is made of its absence later.
			expect(
				store.commands.addHistory(
					NODE,
					create(FinishedCommandSchema, { ...told, failure: "lost", exitCode: undefined }),
				),
			).toBe(false);
			expect(historyOf(store)[0]).toMatchObject({ exitCode: 2, failure: "exit" });
		});
	});

	it("keeps a command whose end came only with a checkpoint, once", async () => {
		await withStore("history-checkpoint", (store) => {
			const ended = {
				...run,
				state: CommandState.FAILED,
				exitCode: 2,
				endedAt: BigInt(NOW + 31_000),
				ssh: true,
				input: "make test\n",
			};
			checkpoint(store, "epoch-1", NOW + 2000, [run]);
			expect(checkpoint(store, "epoch-1", NOW + 32_000, [ended]).finished).toBe(true);
			expect(checkpoint(store, "epoch-1", NOW + 33_000, [ended]).finished).toBe(false);
			expect(historyOf(store)).toHaveLength(1);
			expect(historyOf(store)[0]).toMatchObject({
				state: CommandState.FAILED,
				exitCode: 2,
				seconds: 30,
				endedAt: BigInt(NOW + 31_000),
				ssh: true,
				input: "make test\n",
			});
		});
	});

	it("finds a shell by what was piped into it", async () => {
		await withStore("history-input", (store) => {
			store.commands.addHistory(
				NODE,
				create(FinishedCommandSchema, {
					id: "cmd-sh",
					sessionId: "sess-1",
					argv: "/bin/bash -l",
					input: "psql -c 'drop table t'\n",
					state: CommandState.SUCCEEDED,
					endedAt: BigInt(NOW),
				}),
			);
			const matching = (match: string) =>
				store.commands
					.historyMatching({ project: "", session: "", match }, 0)
					.items.map((f) => f.id);
			expect(matching("drop table")).toEqual(["cmd-sh"]);
			expect(matching("create table")).toEqual([]);
		});
	});
});
