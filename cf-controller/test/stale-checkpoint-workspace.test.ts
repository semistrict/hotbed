import type { ControllerEnv } from "../src/controller-do.ts";
import type { ControllerStore } from "../src/store/index.ts";
import { env, runInDurableObject } from "cloudflare:test";
import { create } from "@bufbuild/protobuf";
import { describe, expect, it } from "vite-plus/test";
import {
	CheckpointSchema,
	PushEventsRequestSchema,
	StampSchema,
	WorkspaceSchema,
	WorkspaceState,
} from "../src/gen/hotbed/v1/hotbed_pb.ts";

describe("NodeStateStore.applyCheckpoint stale checkpoint vs newly created workspace (#17430)", () => {
	it("preserves live workspaces created after checkpoint.seq in the same epoch, and releases them once checkpoint.seq catches up or epoch changes", async () => {
		const id = (env as unknown as ControllerEnv).CONTROLLER.idFromName("stale-checkpoint-ws-17430");
		const stub = (env as unknown as ControllerEnv).CONTROLLER.get(id);

		await runInDurableObject(stub, async (instance) => {
			const store = (instance as unknown as { store: ControllerStore }).store;
			const now = 1_700_000_000_000;
			const nodeId = "node-1";

			store.fleet.join(nodeId, "ubu1", "ramon", now);
			store.projects.add("app", [], create(StampSchema, { at: BigInt(now) }));
			store.sessions.start("sess-1", "agent", "app", { id: "", url: "" }, now);

			// Two workspaces that just finished CreateWorkspace (so creatingSet is now empty):
			// - ws-nofork: fork_millis IS NULL (would previously be DELETEd by stale checkpoint)
			// - ws-forked: fork_millis IS NOT NULL (would previously be released by stale checkpoint)
			expect(store.workspaces.addLive("ws-nofork", "sess-1", nodeId, "agent", now)).toBe(true);
			store.workspaces.noteCreated("ws-nofork", "epoch-1", 11n);

			expect(store.workspaces.addLive("ws-forked", "sess-1", nodeId, "agent", now)).toBe(true);
			store.workspaces.note(
				nodeId,
				create(WorkspaceSchema, {
					id: "ws-forked",
					sessionId: "sess-1",
					nodeId,
					agent: "agent",
					state: WorkspaceState.IDLE,
					createdAt: BigInt(now),
					forkMillis: 420n,
					nodeEpoch: "epoch-1",
					createdSeq: 12n,
				}),
			);

			const byId = () => new Map(store.workspaces.ofSession("sess-1").map((w) => [w.id, w]));

			// 1. Stale checkpoint from epoch-1 at seq=10 arrives AFTER unmarkCreatingWS (creatingSet empty).
			store.nodeState.push(
				nodeId,
				create(PushEventsRequestSchema, {
					epoch: "epoch-1",
					checkpoint: create(CheckpointSchema, { seq: 10n }),
				}),
				now + 1000,
				new Set(),
			);

			const afterStale = byId();
			expect(afterStale.get("ws-nofork")?.released).toBe(false);
			expect(afterStale.get("ws-forked")?.released).toBe(false);

			// 2. Checkpoint at seq=11 in epoch-1 (lacking both): ws-nofork (created_seq=11)
			//    is now covered by the checkpoint and dropped, while ws-forked (created_seq=12)
			//    is still newer than seq=11 and preserved.
			store.nodeState.push(
				nodeId,
				create(PushEventsRequestSchema, {
					epoch: "epoch-1",
					checkpoint: create(CheckpointSchema, { seq: 11n }),
				}),
				now + 2000,
				new Set(),
			);

			const afterSeq11 = byId();
			expect(afterSeq11.get("ws-nofork")).toBeUndefined();
			expect(afterSeq11.get("ws-forked")?.released).toBe(false);

			// 3. Checkpoint from a NEW epoch ("epoch-2", seq=1) lacking ws-forked:
			//    the worker wiped its DB, so ws-forked MUST be released.
			store.nodeState.push(
				nodeId,
				create(PushEventsRequestSchema, {
					epoch: "epoch-2",
					checkpoint: create(CheckpointSchema, { seq: 1n }),
				}),
				now + 3000,
				new Set(),
			);

			expect(byId().get("ws-forked")).toBeUndefined();
			expect(store.workspaces.get("ws-forked").released).toBe(true);
		});
	});
});
