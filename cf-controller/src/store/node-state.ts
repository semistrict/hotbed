import {
	BaseSchema,
	BaseState,
	CommandSchema,
	CommandState,
	CommandUpdate_What,
	CommandUpdate_WhatSchema,
	CommandUpdateSchema,
	InterventionKind,
	ProjectStepsSchema,
	SessionEventSchema,
	WorkspaceSchema,
	WorkspaceState,
	WorkspaceUpdate_What,
	WorkspaceUpdate_WhatSchema,
	WorkspaceUpdateSchema,
	CheckpointSchema,
	type Base,
	type Checkpoint,
	type Command,
	type CommandIntervention,
	type ProjectSteps,
	type SessionEvent,
	type Stamp,
	type Workspace,
	type Event,
	type PushEventsRequest,
} from "../gen/hotbed/v1/hotbed_pb.ts";
import { enumFromWord } from "../enums.ts";
import { big, num, str } from "../sql-values.ts";
import { ErrorCode, hotbedError } from "../errors.ts";
import { isCommandLive } from "../wakeups.ts";
import { create, clone, type DescMessage, type MessageShape } from "@bufbuild/protobuf";
import { idChunks, marshal, truncateUtf8, unmarshal, type SqlKernel } from "./kernel.ts";
import { cellKey } from "./cladefs.ts";
import type { CaptureStore } from "./captures.ts";
import { historyOfCommand, historyOfLostCommand, type CommandStore } from "./commands.ts";
import type { FreshenStore } from "./freshens.ts";
import type { SessionStore } from "./sessions.ts";
import type { WorkspaceStore } from "./workspaces.ts";

export const LOST_DETAIL = "lost: its worker no longer has it (the worker's state was reset)";
/** Max UTF-8 bytes of `argv` embedded in each CommandUpdate session event. */
export const SESSION_EVENT_ARGV_MAX_BYTES = 2048;

export interface NodeStateView {
	bases: Base[];
	workspaces: Workspace[];
	commands: Command[];
	projectSteps: ProjectSteps[];
}

export interface ReadonlyNodeStateView {
	readonly bases: readonly Base[];
	readonly workspaces: readonly Workspace[];
	readonly commands: readonly Command[];
	readonly projectSteps: readonly ProjectSteps[];
}

export interface CommandStateCounts {
	running: number;
	queued: number;
	parked: number;
}

export interface FeedEventRecord {
	at: number;
	kind: string;
	text: string;
	refType: string;
	refId: string;
}

/** What applying a node's pushed events did. */
export interface PushResult {
	applied: bigint;
	appliedAt: bigint;
	checkpointNeeded: boolean;
	finished: boolean;
	lost: string[];
	sessions: Set<string>;
	feedEvents: FeedEventRecord[];
}

function whoStamp(by?: Stamp): string {
	if (by?.session && by?.host) return `session ${by.session} on ${by.host}`;
	if (by?.session) return `session ${by.session}`;
	if (by?.host) return by.host;
	return "someone";
}

function interventionNote(c: Command, iv: CommandIntervention): string {
	const verb =
		iv.kind === InterventionKind.STOP
			? "stopped"
			: iv.kind === InterventionKind.PAUSE
				? "paused"
				: iv.kind === InterventionKind.RESUME
					? "resumed"
					: iv.kind === InterventionKind.START
						? "started"
						: "intervened on";
	let out = `${verb} by ${whoStamp(iv.by)}`;
	if (iv.comment) out += `: ${JSON.stringify(iv.comment)}`;
	out += ".";
	if (iv.diagnosed) {
		out += ` Diagnostics taken as it ${verb}: hotbed diagnostics ${c.id}`;
		if (iv.diagnosticsError) out += ` (not all: ${iv.diagnosticsError})`;
		out += ".";
	} else if (iv.diagnosticsError) {
		out += ` No diagnostics: ${iv.diagnosticsError}.`;
	}
	if (iv.kind === InterventionKind.PAUSE) {
		const sFlag = c.sessionId ? ` -s ${c.sessionId}` : "";
		out += ` It stays paused until resumed: hotbed resume${sFlag} ${c.id}, or its page in the cockpit.`;
	}
	return out;
}

function commandUpdateEvent(what: CommandUpdate_What, c: Command, detail: string): SessionEvent {
	let d = detail;
	if (!d && c.interventions.length > 0) {
		const last = c.interventions[c.interventions.length - 1];
		if (
			(what === CommandUpdate_What.CANCELLED && last.kind === InterventionKind.STOP) ||
			(what === CommandUpdate_What.PAUSED && last.kind === InterventionKind.PAUSE) ||
			(what === CommandUpdate_What.RESUMED && last.kind === InterventionKind.RESUME)
		) {
			d = interventionNote(c, last);
		}
	}
	if (!d && c.reason) {
		d = c.reason;
	}
	return create(SessionEventSchema, {
		detail: d,
		event: {
			case: "command",
			value: create(CommandUpdateSchema, {
				what,
				commandId: c.id,
				argv: truncateUtf8(c.argv, SESSION_EVENT_ARGV_MAX_BYTES),
				description: c.description,
				workspaceId: c.workspaceId,
				state: c.state,
				exitCode: c.exitCode,
			}),
		},
	});
}

function workspaceUpdateEvent(
	what: WorkspaceUpdate_What,
	id: string,
	detail: string,
): SessionEvent {
	return create(SessionEventSchema, {
		detail,
		event: {
			case: "workspace",
			value: create(WorkspaceUpdateSchema, { what, workspaceId: id }),
		},
	});
}

function upsertSorted<T>(arr: T[], item: T, keyOf: (x: T) => string): void {
	const k = keyOf(item);
	let lo = 0;
	let hi = arr.length;
	while (lo < hi) {
		const mid = (lo + hi) >>> 1;
		if (keyOf(arr[mid]!) < k) lo = mid + 1;
		else hi = mid;
	}
	if (lo < arr.length && keyOf(arr[lo]!) === k) {
		arr[lo] = item;
	} else {
		arr.splice(lo, 0, item);
	}
}

function removeSorted<T>(arr: T[], key: string, keyOf: (x: T) => string): boolean {
	let lo = 0;
	let hi = arr.length;
	while (lo < hi) {
		const mid = (lo + hi) >>> 1;
		if (keyOf(arr[mid]!) < key) lo = mid + 1;
		else hi = mid;
	}
	if (lo < arr.length && keyOf(arr[lo]!) === key) {
		arr.splice(lo, 1);
		return true;
	}
	return false;
}

const byId = (x: { id: string }): string => x.id;
const byProject = (x: { project: string }): string => x.project;

/** node_state: each node's bases, workspaces and commands as its event stream and checkpoints report them. */
export class NodeStateStore {
	/**
	 * Per-node parsed node_state views and derived aggregates.
	 * NodeStateStore writes all node_state rows except WorkspaceStore.reconcileMissing
	 * and FleetStore.retire (which notify invalidateWorkspace / invalidateNode), and
	 * sql.onRollback clears all caches on any rolled-back transaction.
	 */
	private readonly viewCache = new Map<string, NodeStateView>();
	private readonly dirtyNodes = new Set<string>();
	private allViewsLoaded = false;
	private readonly buildingBasesCache = new Map<string, Base[]>();
	private readonly commandCountsCache = new Map<string, CommandStateCounts>();
	private readonly toReleaseCache = new Map<string, string[]>();
	/** Cached per-node event-stream cursor `(epoch, applied, applied_at)` to skip SELECT/no-op UPDATE on PushEvents. */
	private readonly streamCursorCache = new Map<
		string,
		{ epoch: string; applied: bigint; appliedAt: bigint }
	>();

	constructor(
		private readonly sql: SqlKernel,
		private readonly commands: CommandStore,
		private readonly freshens: FreshenStore,
		private readonly sessions: SessionStore,
		private readonly workspaces: WorkspaceStore,
		private readonly captures?: CaptureStore,
	) {
		this.sql.onRollback(() => {
			this.invalidateAll();
		});
	}

	private invalidateAll(): void {
		this.viewCache.clear();
		this.dirtyNodes.clear();
		this.allViewsLoaded = false;
		this.buildingBasesCache.clear();
		this.commandCountsCache.clear();
		this.toReleaseCache.clear();
		this.streamCursorCache.clear();
	}

	private markNodeDirty(nodeId: string, kind?: string): void {
		this.viewCache.delete(nodeId);
		if (this.allViewsLoaded) {
			this.dirtyNodes.add(nodeId);
		}
		if (!kind || kind === "base") this.buildingBasesCache.delete(nodeId);
		if (!kind || kind === "command") this.commandCountsCache.delete(nodeId);
		if (!kind || kind === "workspace") this.toReleaseCache.delete(nodeId);
	}

	/** Invalidates cached `toRelease(nodeId)` results after workspace or session lifecycle changes. */
	invalidateToRelease(nodeId?: string): void {
		if (nodeId) {
			this.toReleaseCache.delete(nodeId);
		} else {
			this.toReleaseCache.clear();
		}
	}

	/** Drops per-node caches when a worker is retired. */
	invalidateNode(nodeId: string): void {
		this.viewCache.delete(nodeId);
		this.dirtyNodes.delete(nodeId);
		this.buildingBasesCache.delete(nodeId);
		this.commandCountsCache.delete(nodeId);
		this.toReleaseCache.delete(nodeId);
		this.streamCursorCache.delete(nodeId);
	}

	/** Patches any cached node view holding wsId after an external DELETE FROM node_state. */
	invalidateWorkspace(wsId: string): void {
		for (const v of this.viewCache.values()) {
			removeSorted(v.workspaces, wsId, byId);
		}
		this.toReleaseCache.clear();
	}

	push(
		nodeId: string,
		req: PushEventsRequest,
		nowMs: number,
		creating: Set<string>,
		nodeHost = "",
	): PushResult {
		return this.sql.tx(() => {
			const out: PushResult = {
				applied: 0n,
				appliedAt: 0n,
				checkpointNeeded: false,
				finished: false,
				lost: [],
				sessions: new Set(),
				feedEvents: [],
			};
			let cursor = this.streamCursorCache.get(nodeId);
			if (cursor === undefined) {
				const stRow = this.sql.first(
					"SELECT epoch, applied, applied_at FROM nodes WHERE id = ?",
					nodeId,
				);
				if (!stRow) {
					throw hotbedError(ErrorCode.NotJoined, `node ${nodeId} has not joined this cluster`);
				}
				cursor = {
					epoch: str(stRow.epoch),
					applied: big(stRow.applied),
					appliedAt: big(stRow.applied_at),
				};
				this.streamCursorCache.set(nodeId, cursor);
			}
			const prevEpoch = cursor.epoch;
			const prevApplied = cursor.applied;
			const prevAppliedAt = cursor.appliedAt;
			let epoch = prevEpoch;
			out.applied = prevApplied;
			out.appliedAt = prevAppliedAt;

			if (req.checkpoint) {
				if (req.epoch !== epoch) {
					out.applied = 0n;
				}
				this.applyEvents(nodeId, req.events, out, nodeHost);
				this.applyCheckpoint(nodeId, req.epoch, req.checkpoint, nowMs, creating, out, nodeHost);
				epoch = req.epoch;
				out.applied = req.checkpoint.seq;
				if (
					req.events.length === 0 ||
					req.events[req.events.length - 1].seq !== req.checkpoint.seq
				) {
					out.appliedAt = 0n;
				}
			} else if (req.epoch !== epoch) {
				return { ...out, applied: 0n, checkpointNeeded: true };
			} else if (!this.follows(req, out)) {
				return { ...out, checkpointNeeded: true };
			} else {
				this.applyEvents(nodeId, req.events, out, nodeHost);
			}

			if (epoch !== prevEpoch || out.applied !== prevApplied || out.appliedAt !== prevAppliedAt) {
				this.sql.exec(
					"UPDATE nodes SET epoch = ?, applied = ?, applied_at = ? WHERE id = ?",
					epoch,
					out.applied,
					out.appliedAt,
					nodeId,
				);
				this.streamCursorCache.set(nodeId, {
					epoch,
					applied: out.applied,
					appliedAt: out.appliedAt,
				});
			}
			return out;
		});
	}

	private follows(req: PushEventsRequest, at: PushResult): boolean {
		let afterAt = req.afterAt;
		for (const ev of req.events) {
			if (ev.seq <= at.applied) {
				if (ev.seq === at.applied) afterAt = ev.at;
				continue;
			}
			if (ev.seq !== at.applied + 1n) return false;
			return afterAt === 0n || at.appliedAt === 0n || afterAt === at.appliedAt;
		}
		return true;
	}

	private applyEvents(nodeId: string, events: Event[], out: PushResult, nodeHost = ""): void {
		for (const ev of events) {
			if (ev.seq <= out.applied) continue;
			if (ev.feed) {
				out.feedEvents.push({
					at: Number(ev.feed.at),
					kind: ev.feed.kind,
					text: ev.feed.text,
					refType: ev.feed.ref?.type ?? "",
					refId: ev.feed.ref?.id ?? "",
				});
			}
			switch (ev.change.case) {
				case "base": {
					const bc = ev.change.value;
					if (bc.base) {
						if (bc.what === "collected") {
							this.dropState(nodeId, "base", bc.base.id);
						} else {
							this.putState(nodeId, "base", bc.base.id, BaseSchema, bc.base);
							this.freshens.upsertFromBase(
								nodeId,
								bc.base,
								bc.what,
								bc.detail,
								Number(ev.at),
								nodeHost,
							);
						}
					}
					break;
				}
				case "projectSteps": {
					const ps = ev.change.value;
					if (ps.project) {
						this.putState(nodeId, "project_steps", ps.project, ProjectStepsSchema, ps);
					}
					break;
				}
				case "workspace": {
					const wc = ev.change.value;
					const ws = wc.workspace;
					if (ws) {
						const owner = this.workspaces.ownerOf(ws.id);
						if (owner !== null && owner !== nodeId) {
							if (wc.what === "forgotten") {
								this.dropState(nodeId, "workspace", ws.id);
							}
							break;
						}
						if (wc.what === "forgotten") {
							this.dropState(nodeId, "workspace", ws.id);
						} else {
							this.putState(nodeId, "workspace", ws.id, WorkspaceSchema, ws);
							this.workspaces.note(nodeId, ws);
							if (wc.what === "captured") {
								this.captures?.completeByWorkspace(ws.id);
							} else if (
								ws.captureId &&
								ws.captureBase &&
								ws.cladefsCell &&
								ws.cladefsCell.cell > 0n
							) {
								this.captures?.syncFromWorkspace(ws, nodeId, ws.cladefsCell.arch, Number(ev.at));
							}
							if (wc.what === "ready" || wc.what === "failed") {
								if (
									this.sessions.recordEvent(
										ws.sessionId,
										ev.at,
										workspaceUpdateEvent(
											enumFromWord(WorkspaceUpdate_WhatSchema, wc.what),
											ws.id,
											wc.detail,
										),
									)
								) {
									out.sessions.add(ws.sessionId);
								}
							} else if (wc.what === "synced" || wc.what === "active") {
								this.sessions.touch(ws.sessionId, Number(ev.at));
							}
						}
					}
					break;
				}
				case "command": {
					const cc = ev.change.value;
					const cmd = cc.command;
					if (cmd) {
						const owner = this.commands.ownerOf(cmd.id);
						if (owner !== null && owner !== nodeId) {
							if (cc.what === "forgotten") {
								this.dropState(nodeId, "command", cmd.id);
							}
							break;
						}
						if (cc.what === "forgotten") {
							this.dropState(nodeId, "command", cmd.id);
						} else {
							this.putState(nodeId, "command", cmd.id, CommandSchema, cmd);
							if (cmd.kind === "freshen") {
								this.freshens.upsertFromCommand(
									nodeId,
									cmd,
									cc.what,
									cc.detail,
									Number(ev.at),
									nodeHost,
								);
							}
							this.commands.add(cmd.id, cmd.sessionId, nodeId, cmd.workspaceId, Number(ev.at));
							if (cc.finished) {
								this.commands.addHistory(nodeId, cc.finished);
								out.finished = true;
							}
							const what: CommandUpdate_What = enumFromWord(CommandUpdate_WhatSchema, cc.what);
							if (what !== CommandUpdate_What.UNSPECIFIED) {
								if (
									this.sessions.recordEvent(
										cmd.sessionId,
										ev.at,
										commandUpdateEvent(what, cmd, cc.detail),
									)
								) {
									out.sessions.add(cmd.sessionId);
								}
							} else if (cc.what === "queued") {
								this.sessions.touch(cmd.sessionId, Number(ev.at));
							}
						}
					}
					break;
				}
			}
			out.applied = ev.seq;
			out.appliedAt = ev.at;
		}
	}

	private applyCheckpoint(
		nodeId: string,
		cpEpoch: string,
		cp: Checkpoint,
		nowMs: number,
		creating: Set<string>,
		out: PushResult,
		nodeHost = "",
	): void {
		const old = this.cachedView(nodeId);
		const keptWS = new Set(cp.workspaces.map((w) => w.id));
		const keptCmd = new Set(cp.commands.map((c) => c.id));
		const at = BigInt(nowMs);
		const lostWS = new Set<string>();

		// Live workspaces recorded on this node. Any row created in the same
		// worker epoch at a seq > cp.seq finished creating after this checkpoint
		// was built and must not be judged missing by a stale checkpoint (#17430).
		const liveRows = this.sql.rows(
			"SELECT id, fork_millis, node_epoch, created_seq FROM workspaces WHERE node_id = ? AND released_at IS NULL",
			nodeId,
		);
		const newerThanCheckpoint = new Set<string>();
		for (const w of liveRows) {
			if (
				cpEpoch !== "" &&
				w.node_epoch !== null &&
				w.node_epoch !== undefined &&
				str(w.node_epoch) === cpEpoch &&
				w.created_seq !== null &&
				w.created_seq !== undefined &&
				big(w.created_seq) > cp.seq
			) {
				newerThanCheckpoint.add(str(w.id));
			}
		}

		for (const w of old.workspaces) {
			if (
				keptWS.has(w.id) ||
				creating.has(w.id) ||
				newerThanCheckpoint.has(w.id) ||
				w.state === WorkspaceState.RELEASED ||
				!w.sessionId
			) {
				continue;
			}
			const owner = this.workspaces.ownerOf(w.id);
			if (owner !== null && owner !== nodeId) continue;
			lostWS.add(w.id);
			this.workspaces.release(w.id, nowMs, `its node ${nodeId} no longer has it (checkpoint)`);
			if (
				this.sessions.recordEvent(
					w.sessionId,
					at,
					workspaceUpdateEvent(WorkspaceUpdate_What.FAILED, w.id, LOST_DETAIL),
				)
			) {
				out.sessions.add(w.sessionId);
			}
		}

		for (const w of liveRows) {
			const id = str(w.id);
			if (keptWS.has(id) || lostWS.has(id) || creating.has(id) || newerThanCheckpoint.has(id)) {
				continue;
			}
			if (w.fork_millis === null || w.fork_millis === undefined) {
				this.workspaces.drop(id);
			} else {
				this.workspaces.release(id, nowMs, `its node ${nodeId} no longer has it (checkpoint)`);
			}
		}

		const oldCmdById = new Map(old.commands.map((c) => [c.id, c]));
		for (const c of old.commands) {
			if (keptCmd.has(c.id) || !isCommandLive(c.state)) continue;
			const owner = this.commands.ownerOf(c.id);
			if (owner !== null && owner !== nodeId) continue;
			out.lost.push(c.id);
			if (c.kind !== "freshen") {
				this.commands.addHistory(nodeId, historyOfLostCommand(c, nowMs, LOST_DETAIL));
			}
			const lost = clone(CommandSchema, c);
			lost.state = CommandState.CANCELLED;
			if (
				this.sessions.recordEvent(
					c.sessionId,
					at,
					commandUpdateEvent(CommandUpdate_What.CANCELLED, lost, LOST_DETAIL),
				)
			) {
				out.sessions.add(c.sessionId);
			}
		}

		// Reconcile commands that were live before the checkpoint and appear in
		// the checkpoint as ended or paused: if their transition event was
		// skipped (e.g. epoch reset or oversized batch triggering a checkpoint),
		// emit the session event so `hotbed poll` still reports it.
		for (const c of cp.commands) {
			const owner = this.commands.ownerOf(c.id);
			if (owner !== null && owner !== nodeId) continue;
			const prev = oldCmdById.get(c.id);
			if (!c.sessionId || !prev || prev.state === c.state || !isCommandLive(prev.state)) {
				continue;
			}
			let what: CommandUpdate_What = CommandUpdate_What.UNSPECIFIED;
			let detail = c.reason;
			switch (c.state) {
				case CommandState.CANCELLED:
					what = CommandUpdate_What.CANCELLED;
					break;
				case CommandState.PAUSED:
					what = CommandUpdate_What.PAUSED;
					break;
				case CommandState.SUCCEEDED:
				case CommandState.FAILED:
					what = CommandUpdate_What.EXITED;
					if (!detail && c.exitCode !== undefined) {
						detail = `exit ${c.exitCode}`;
					}
					break;
			}
			if (what !== CommandUpdate_What.UNSPECIFIED) {
				const evAt = c.endedAt && c.endedAt > 0n ? c.endedAt : at;
				if (this.sessions.recordEvent(c.sessionId, evAt, commandUpdateEvent(what, c, detail))) {
					out.sessions.add(c.sessionId);
				}
			}
		}

		const nextView: NodeStateView = {
			bases: [],
			workspaces: [],
			commands: [],
			projectSteps: [],
		};
		this.markNodeDirty(nodeId);
		this.sql.exec("DELETE FROM node_state WHERE node_id = ?", nodeId);
		this.viewCache.set(nodeId, nextView);
		this.dirtyNodes.delete(nodeId);
		for (const b of cp.bases) {
			this.putState(nodeId, "base", b.id, BaseSchema, b);
			this.freshens.upsertFromBase(nodeId, b, "", "", nowMs, nodeHost);
		}
		for (const w of cp.workspaces) {
			const owner = this.workspaces.ownerOf(w.id);
			if (owner !== null && owner !== nodeId) continue;
			this.putState(nodeId, "workspace", w.id, WorkspaceSchema, w);
			this.workspaces.note(nodeId, w);
			if (w.captureId && w.captureBase && w.cladefsCell && w.cladefsCell.cell > 0n) {
				this.captures?.syncFromWorkspace(w, nodeId, w.cladefsCell.arch, nowMs);
			}
		}
		for (const c of cp.commands) {
			const owner = this.commands.ownerOf(c.id);
			if (owner !== null && owner !== nodeId) continue;
			this.putState(nodeId, "command", c.id, CommandSchema, c);
			if (c.kind === "freshen") {
				this.freshens.upsertFromCommand(nodeId, c, "", "", nowMs, nodeHost);
			}
			this.commands.add(c.id, c.sessionId, nodeId, c.workspaceId, Number(c.queuedAt));
			// The event of its end, which carries its history, may be one the
			// checkpoint stands in for. History keeps no freshen: freshens do.
			if (c.kind !== "freshen" && !isCommandLive(c.state) && c.endedAt !== undefined) {
				const f = historyOfCommand(c, c.state === CommandState.FAILED ? "exit" : "");
				if (this.commands.addHistory(nodeId, f)) out.finished = true;
			}
		}
		for (const ps of cp.projectSteps) {
			if (ps.project) {
				this.putState(nodeId, "project_steps", ps.project, ProjectStepsSchema, ps);
			}
		}
	}

	private invalidateDerived(
		nodeId: string,
		kind: "base" | "workspace" | "command" | "project_steps",
	): void {
		if (kind === "base") this.buildingBasesCache.delete(nodeId);
		else if (kind === "command") this.commandCountsCache.delete(nodeId);
		else if (kind === "workspace") this.toReleaseCache.delete(nodeId);
	}

	private putState<T extends DescMessage>(
		nodeId: string,
		kind: "base" | "workspace" | "command" | "project_steps",
		id: string,
		schema: T,
		msg: MessageShape<T>,
	): void {
		const doc = marshal(schema, msg);
		try {
			this.sql.exec(
				"INSERT INTO node_state (node_id, kind, id, doc) VALUES (?, ?, ?, ?) ON CONFLICT (node_id, kind, id) DO UPDATE SET doc = excluded.doc",
				nodeId,
				kind,
				id,
				doc,
			);
		} catch (err) {
			this.markNodeDirty(nodeId, kind);
			throw err;
		}
		this.invalidateDerived(nodeId, kind);
		const warm = this.viewCache.get(nodeId);
		if (warm !== undefined) {
			const copy = clone(schema, msg);
			if (kind === "base") upsertSorted(warm.bases, copy as unknown as Base, byId);
			else if (kind === "workspace")
				upsertSorted(warm.workspaces, copy as unknown as Workspace, byId);
			else if (kind === "command") upsertSorted(warm.commands, copy as unknown as Command, byId);
			else upsertSorted(warm.projectSteps, copy as unknown as ProjectSteps, byProject);
		} else if (this.allViewsLoaded) {
			this.dirtyNodes.add(nodeId);
		}
	}

	private dropState(
		nodeId: string,
		kind: "base" | "workspace" | "command" | "project_steps",
		id: string,
	): void {
		try {
			this.sql.exec(
				"DELETE FROM node_state WHERE node_id = ? AND kind = ? AND id = ?",
				nodeId,
				kind,
				id,
			);
		} catch (err) {
			this.markNodeDirty(nodeId, kind);
			throw err;
		}
		this.invalidateDerived(nodeId, kind);
		const warm = this.viewCache.get(nodeId);
		if (warm !== undefined) {
			if (kind === "base") removeSorted(warm.bases, id, byId);
			else if (kind === "workspace") removeSorted(warm.workspaces, id, byId);
			else if (kind === "command") removeSorted(warm.commands, id, byId);
			else removeSorted(warm.projectSteps, id, byProject);
		} else if (this.allViewsLoaded) {
			this.dirtyNodes.add(nodeId);
		}
	}

	private cloneView(v: NodeStateView): NodeStateView {
		return {
			bases: v.bases.map((b) => clone(BaseSchema, b)),
			workspaces: v.workspaces.map((w) => clone(WorkspaceSchema, w)),
			commands: v.commands.map((c) => clone(CommandSchema, c)),
			projectSteps: v.projectSteps.map((ps) => clone(ProjectStepsSchema, ps)),
		};
	}

	private cachedView(nodeId: string): NodeStateView {
		let v = this.viewCache.get(nodeId);
		if (v === undefined) {
			v = { bases: [], workspaces: [], commands: [], projectSteps: [] };
			for (const r of this.sql.exec(
				"SELECT kind, doc FROM node_state WHERE node_id = ? ORDER BY kind, id",
				nodeId,
			)) {
				this.foldRow(v, str(r.kind), str(r.doc));
			}
			this.viewCache.set(nodeId, v);
			this.dirtyNodes.delete(nodeId);
		}
		return v;
	}

	view(nodeId: string): NodeStateView {
		return this.cloneView(this.cachedView(nodeId));
	}

	/**
	 * Bases currently in BASE_STATE_BUILDING on nodeId, cached per node and
	 * invalidated whenever a base row on nodeId changes.
	 */
	buildingBases(nodeId: string): Base[] {
		let cached = this.buildingBasesCache.get(nodeId);
		if (cached === undefined) {
			const warmView = this.viewCache.get(nodeId);
			if (warmView !== undefined) {
				cached = warmView.bases.filter((b) => b.state === BaseState.BUILDING);
			} else {
				cached = this.sql
					.rows(
						`SELECT doc FROM node_state
						 WHERE node_id = ? AND kind = 'base'
						   AND json_extract(doc, '$.state') = 'BASE_STATE_BUILDING'
						 ORDER BY id`,
						nodeId,
					)
					.map((r) => unmarshal(BaseSchema, str(r.doc)));
			}
			this.buildingBasesCache.set(nodeId, cached);
		}
		return cached.map((b) => clone(BaseSchema, b));
	}

	/**
	 * Live command state counts (running, queued, parked) on nodeId, cached per
	 * node and invalidated whenever a command row on nodeId changes.
	 */
	commandStateCounts(nodeId: string): CommandStateCounts {
		let cached = this.commandCountsCache.get(nodeId);
		if (cached === undefined) {
			const warmView = this.viewCache.get(nodeId);
			if (warmView !== undefined) {
				let running = 0;
				let queued = 0;
				let parked = 0;
				for (const c of warmView.commands) {
					if (c.state === CommandState.RUNNING) running++;
					else if (c.state === CommandState.QUEUED) queued++;
					else if (c.state === CommandState.PARKED || c.state === CommandState.PAUSED) parked++;
				}
				cached = { running, queued, parked };
			} else {
				const counts = this.sql
					.exec(
						`SELECT
							COALESCE(SUM(CASE WHEN json_extract(doc, '$.state') = 'COMMAND_STATE_RUNNING' THEN 1 ELSE 0 END), 0) AS running,
							COALESCE(SUM(CASE WHEN json_extract(doc, '$.state') = 'COMMAND_STATE_QUEUED' THEN 1 ELSE 0 END), 0) AS queued,
							COALESCE(SUM(CASE WHEN json_extract(doc, '$.state') IN ('COMMAND_STATE_PARKED', 'COMMAND_STATE_PAUSED') THEN 1 ELSE 0 END), 0) AS parked
						 FROM node_state WHERE node_id = ? AND kind = 'command'`,
						nodeId,
					)
					.one();
				cached = {
					running: num(counts.running),
					queued: num(counts.queued),
					parked: num(counts.parked),
				};
			}
			this.commandCountsCache.set(nodeId, cached);
		}
		return { ...cached };
	}

	private ensureAllViewsFresh(): void {
		if (!this.allViewsLoaded) {
			this.viewCache.clear();
			this.dirtyNodes.clear();
			for (const r of this.sql.exec(
				"SELECT node_id, kind, doc FROM node_state ORDER BY node_id, kind, id",
			)) {
				const nid = str(r.node_id);
				let v = this.viewCache.get(nid);
				if (!v) {
					v = { bases: [], workspaces: [], commands: [], projectSteps: [] };
					this.viewCache.set(nid, v);
				}
				this.foldRow(v, str(r.kind), str(r.doc));
			}
			this.allViewsLoaded = true;
		} else if (this.dirtyNodes.size > 0) {
			for (const nid of this.dirtyNodes) {
				this.cachedView(nid);
			}
		}
	}

	allViews(): Map<string, NodeStateView> {
		this.ensureAllViewsFresh();
		const out = new Map<string, NodeStateView>();
		for (const [nid, v] of this.viewCache) {
			if (
				v.bases.length > 0 ||
				v.workspaces.length > 0 ||
				v.commands.length > 0 ||
				v.projectSteps.length > 0
			) {
				out.set(nid, this.cloneView(v));
			}
		}
		return out;
	}

	/**
	 * Read-only view of all cached node states without deep-cloning protobuf
	 * messages. Callers MUST NOT mutate returned messages or hold references
	 * across async boundaries.
	 */
	allViewsReadonly(): ReadonlyMap<string, ReadonlyNodeStateView> {
		this.ensureAllViewsFresh();
		return this.viewCache;
	}

	/**
	 * Counts live commands belonging to sessionId across all nodes directly from
	 * the warm viewCache (zero protobuf clones), avoiding full-fleet cloning on
	 * every PollSession wakeup.
	 */
	liveCommandCountForSession(sessionId: string): number {
		this.ensureAllViewsFresh();
		let live = 0;
		for (const v of this.viewCache.values()) {
			for (const c of v.commands) {
				if (c.sessionId === sessionId && isCommandLive(c.state)) live++;
			}
		}
		return live;
	}

	/**
	 * Adds every sessionId with a live non-freshen command across all nodes into
	 * out without cloning node_state views.
	 */
	addLiveWorkSessionIds(out: Set<string>): void {
		this.ensureAllViewsFresh();
		for (const v of this.viewCache.values()) {
			for (const c of v.commands) {
				if (c.sessionId && c.kind !== "freshen" && isCommandLive(c.state)) {
					out.add(c.sessionId);
				}
			}
		}
	}

	/**
	 * Reports whether nodeId currently has any live command, active/preparing
	 * workspace, or building base, read directly from the warm viewCache without
	 * cloning protobuf messages.
	 */
	hasActiveWork(nodeId: string): boolean {
		const v = this.cachedView(nodeId);
		for (const c of v.commands) {
			if (isCommandLive(c.state)) return true;
		}
		for (const w of v.workspaces) {
			if (w.state === WorkspaceState.ACTIVE || w.state === WorkspaceState.PREPARING) {
				return true;
			}
		}
		for (const b of v.bases) {
			if (b.state === BaseState.BUILDING) return true;
		}
		return false;
	}

	/** Command view by id on the first node (by node_id) holding it, served from cache when warm. */
	commandById(id: string): { nodeId: string; cmd: Command } | null {
		if (this.allViewsLoaded) {
			this.ensureAllViewsFresh();
			const nodeIds = [...this.viewCache.keys()].sort();
			for (const nid of nodeIds) {
				const cmd = this.viewCache.get(nid)?.commands.find((c) => c.id === id);
				if (cmd) return { nodeId: nid, cmd: clone(CommandSchema, cmd) };
			}
			return null;
		}
		const r = this.sql.first(
			"SELECT node_id, doc FROM node_state WHERE kind = 'command' AND id = ? ORDER BY node_id LIMIT 1",
			id,
		);
		if (!r) return null;
		return { nodeId: str(r.node_id), cmd: unmarshal(CommandSchema, str(r.doc)) };
	}

	/** Base built by commandId on the first node (by node_id, id) holding it, served from cache when warm. */
	baseBuiltBy(commandId: string): { nodeId: string; base: Base } | null {
		if (this.allViewsLoaded) {
			this.ensureAllViewsFresh();
			const nodeIds = [...this.viewCache.keys()].sort();
			for (const nid of nodeIds) {
				const base = this.viewCache.get(nid)?.bases.find((b) => b.command === commandId);
				if (base) return { nodeId: nid, base: clone(BaseSchema, base) };
			}
			return null;
		}
		const r = this.sql.first(
			"SELECT node_id, doc FROM node_state WHERE kind = 'base' AND json_extract(doc, '$.command') = ? ORDER BY node_id, id LIMIT 1",
			commandId,
		);
		if (!r) return null;
		return { nodeId: str(r.node_id), base: unmarshal(BaseSchema, str(r.doc)) };
	}

	private foldRow(v: NodeStateView, kind: string, doc: string): void {
		if (kind === "base") v.bases.push(unmarshal(BaseSchema, doc));
		else if (kind === "workspace") v.workspaces.push(unmarshal(WorkspaceSchema, doc));
		else if (kind === "command") v.commands.push(unmarshal(CommandSchema, doc));
		else if (kind === "project_steps") v.projectSteps.push(unmarshal(ProjectStepsSchema, doc));
	}

	/**
	 * Atomically transfers ownership of a workspace and its live commands from
	 * fromNodeId to toNodeId in workspaces, commands, and node_state. Once this
	 * transaction commits, delayed events or checkpoints from fromNodeId for
	 * these IDs are ignored by applyEvents / applyCheckpoint.
	 */
	migrateWorkspaceState(
		wsId: string,
		fromNodeId: string,
		toNodeId: string,
		ws: Workspace | undefined,
		cmds: Command[],
		nowMs: number,
	): void {
		this.sql.tx(() => {
			this.workspaces.reassignNode(wsId, toNodeId);
			this.dropState(fromNodeId, "workspace", wsId);
			if (ws) {
				this.putState(toNodeId, "workspace", ws.id, WorkspaceSchema, ws);
			}
			const cmdIds = cmds.map((c) => c.id);
			if (cmdIds.length > 0) {
				this.commands.reassignNode(cmdIds, toNodeId);
			}
			for (const c of cmds) {
				this.dropState(fromNodeId, "command", c.id);
				this.putState(toNodeId, "command", c.id, CommandSchema, c);
				this.commands.add(c.id, c.sessionId, toNodeId, c.workspaceId, Number(c.queuedAt) || nowMs);
			}
		});
	}

	/**
	 * The cells (cellKey) the workspaces of every node are forked from
	 * (CladefsCell.forked_from), but for the released ones.
	 */
	workspaceOrigins(): Set<string> {
		const out = new Set<string>();
		for (const v of this.allViewsReadonly().values()) {
			for (const w of v.workspaces) {
				const from = w.cladefsCell?.forkedFrom;
				if (from && w.state !== WorkspaceState.RELEASED) out.add(cellKey(from));
			}
		}
		return out;
	}

	toRelease(nodeId: string): string[] {
		const cached = this.toReleaseCache.get(nodeId);
		if (cached !== undefined) return [...cached];
		const nonReleasedIds: string[] = [];
		for (const w of this.cachedView(nodeId).workspaces) {
			if (w.state !== WorkspaceState.RELEASED) {
				nonReleasedIds.push(w.id);
			}
		}
		if (nonReleasedIds.length === 0) {
			this.toReleaseCache.set(nodeId, []);
			return [];
		}
		const out: string[] = [];
		for (const c of idChunks(nonReleasedIds)) {
			for (const r of this.sql.rows(
				`SELECT w.id
				 FROM workspaces w
				 LEFT JOIN sessions sess ON sess.id = w.session_id
				 WHERE w.id IN (${c.ph})
				   AND w.node_id = ?
				   AND (w.released_at IS NOT NULL OR sess.ended_at IS NOT NULL)`,
				...c.ids,
				nodeId,
			)) {
				out.push(str(r.id));
			}
		}
		out.sort();
		this.toReleaseCache.set(nodeId, out);
		return [...out];
	}

	checkpoint(nodeId: string): Checkpoint {
		const cached = this.streamCursorCache.get(nodeId);
		const seq =
			cached !== undefined
				? cached.applied
				: big(this.sql.exec("SELECT applied FROM nodes WHERE id = ?", nodeId).one().applied);
		const v = this.view(nodeId);
		return create(CheckpointSchema, {
			seq,
			bases: v.bases,
			workspaces: v.workspaces,
			commands: v.commands,
			projectSteps: v.projectSteps,
		});
	}
}
