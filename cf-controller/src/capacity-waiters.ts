import type { MetaKV } from "./builds.ts";

/** The key in kv_meta of the waits to remember across a restart. */
const REMEMBERED_KEY = "capacity-waiters";

/**
 * How long a restarted controller keeps the places of the runs that waited at
 * the one before: long enough for their clients to ask again. As long as a
 * worker keeps the room it was last told of (keptRoomsFor).
 */
const RETURN_MS = 30_000;

/** A place in line as remembered. */
interface RememberedWait extends Omit<CapacityWait, "untilMs"> {
	/** The end of one a restart left, which another does not put off; none while its client is here. */
	untilMs?: number;
}

/** A wait that a restart left, by the key it is kept under: no client's to replace or end. */
class LeftWait {
	constructor(readonly untilMs: number) {}
}

/** A run that waits at the controller for a node to have room for it. */
export interface CapacityWait {
	/** The session whose run it is. */
	session: string;
	/** The architecture it asked for; "" for any. */
	arch: string;
	/** The host names of the nodes that place it once enough of the work there ends (ChooseResult.fullHosts). */
	hosts: readonly string[];
	/** When it is taken to have gone unless it says otherwise (ctrl.now()). */
	untilMs: number;
}

/** The wait a node's next room is kept for. */
export interface RoomKeptFor {
	session: string;
	priority: number;
}

function normalArch(arch: string): string {
	return arch.trim().toLowerCase();
}

/**
 * The agents' and the user's runs that wait for room on a node, CI jobs (which
 * queue by themselves) left out. The nodes' next room is theirs before that of
 * a session with a lower priority (Session.priority) or of scheduled CI
 * (#19101). They wait in memory: a client whose controller restarts asks again.
 * Meanwhile the room would go to others, so the places of sessions with a raised
 * priority, few and seldom, are written down (#20327). Which client a place was
 * of is not known after a restart, so it stands until its time is up, though
 * its run may be placed before that.
 */
export class CapacityWaiters {
	private readonly waits = new Map<unknown, CapacityWait>();

	constructor(
		private readonly now: () => number,
		/** A session's priority as it is now, so that a change counts for a run that waits already. */
		readonly priorityOf: (sessionId: string) => number,
		/** Called when room kept from others no longer is: they are to look again. */
		private readonly onRoomFreed: () => void,
		/** Outlives the controller; without one, a restart forgets who waits. */
		private readonly memory?: MetaKV,
	) {
		for (const { untilMs = now() + RETURN_MS, ...w } of JSON.parse(
			memory?.get(REMEMBERED_KEY) || "[]",
		) as RememberedWait[]) {
			this.waits.set(new LeftWait(untilMs), { ...w, untilMs });
		}
		this.remember();
	}

	/** A run's place in line, from its placement's start to its end. */
	turn(): CapacityTurn {
		return new CapacityTurn(this);
	}

	/** Whether any run waits that a node of arch could take ("" for any). */
	waitingFor(arch: string): boolean {
		const target = normalArch(arch);
		return this.live().some((w) => !target || !w.arch || w.arch === target);
	}

	/**
	 * Who the room on host is kept for ahead of a run of session ("" for one
	 * that is yet to start): the highest priority above its own that waits for
	 * that node.
	 */
	keptFor(host: string, session: string): RoomKeptFor | undefined {
		return this.highest(host, this.priorityOf(session));
	}

	/** Who host's next room is for: the highest priority that waits for that node. */
	next(host: string): RoomKeptFor | undefined {
		return this.highest(host, -Infinity);
	}

	private highest(host: string, above: number): RoomKeptFor | undefined {
		let best: RoomKeptFor | undefined;
		for (const w of this.live()) {
			if (!w.hosts.includes(host)) continue;
			const p = this.priorityOf(w.session);
			if (p > (best?.priority ?? above)) best = { session: w.session, priority: p };
		}
		return best;
	}

	/** Keeps wait under key, in place of the one under instead; CapacityTurn's to call. */
	set(key: unknown, wait: CapacityWait, instead: unknown): void {
		if (!wait.session) return;
		this.waits.delete(instead);
		this.waits.set(key, { ...wait, arch: normalArch(wait.arch) });
		this.remember();
	}

	/** Forgets the wait under key; CapacityTurn's to call. */
	delete(key: unknown): void {
		const gone = this.waits.get(key);
		if (!gone) return;
		this.waits.delete(key);
		this.remember();
		const priority = this.priorityOf(gone.session);
		if (this.live().some((w) => this.priorityOf(w.session) < priority)) this.onRoomFreed();
	}

	private live(): CapacityWait[] {
		if (this.prune()) this.remember();
		return [...this.waits.values()];
	}

	/** Forgets the waits whose time is up, and says whether there were any. */
	private prune(): boolean {
		const now = this.now();
		let gone = false;
		for (const [key, w] of this.waits) {
			if (w.untilMs <= now) gone = this.waits.delete(key);
		}
		return gone;
	}

	/**
	 * Writes down the places of the sessions with a raised priority, if they
	 * changed: also to be called when a session's priority did.
	 */
	remember(): void {
		if (!this.memory) return;
		this.prune();
		const places = new Set<string>();
		for (const [key, { session, arch, hosts }] of this.waits) {
			if (this.priorityOf(session) <= 0) continue;
			const untilMs = key instanceof LeftWait ? key.untilMs : undefined;
			const place: RememberedWait = { session, arch, hosts: [...hosts].sort(), untilMs };
			places.add(JSON.stringify(place));
		}
		const next = `[${[...places].sort().join(",")}]`;
		if (next !== (this.memory.get(REMEMBERED_KEY) || "[]")) this.memory.set(REMEMBERED_KEY, next);
	}
}

/**
 * One run's place among the CapacityWaiters. Runs of a session wait each for
 * itself, so that one placed does not give up the others' places. Between a
 * refusal and its client's retry, which nothing ties together but the session,
 * the place is the session's.
 */
export class CapacityTurn {
	constructor(private readonly waiters: CapacityWaiters) {}

	/** It waits here. */
	wait(w: CapacityWait): void {
		this.waiters.set(this, w, w.session);
	}

	/** It is refused for now, and its client is to ask again before w.untilMs. */
	retry(w: CapacityWait): void {
		this.waiters.set(w.session, w, this);
	}

	/** It has a node, or failed for good: it waits no more. */
	done(session: string): void {
		this.waiters.delete(this);
		this.waiters.delete(session);
	}

	/** The request ended, however it did. */
	end(): void {
		this.waiters.delete(this);
	}
}
