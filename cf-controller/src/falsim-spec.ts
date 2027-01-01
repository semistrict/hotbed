import { ErrorCode, hotbedError } from "./errors.ts";

type NodeInput = { root?: unknown; mounts?: Array<{ source?: unknown }>; disk_image?: unknown };
type Cluster = { nodes?: NodeInput[] };

// Placement and active-run GC must see the same immutable cells, including
// file subpaths and the nested cluster spec in a minimized reproducer.
export function snapshotInputs(specJson: string) {
	let parsed: Cluster & { spec?: Cluster };
	try {
		parsed = JSON.parse(specJson) as typeof parsed;
	} catch (err) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`invalid spec_json: ${err instanceof Error ? err.message : String(err)}`,
		);
	}
	const roots = new Set<string>();
	const mounts = new Set<string>();
	const addMount = (source: unknown) => {
		if (
			typeof source !== "string" ||
			!/^cladefs-snap:\/\/fsnap-[a-zA-Z0-9_-]+(?:\/[^/\0]+)*$/.test(source) ||
			source.split("/").some((p) => p === "." || p === "..")
		) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				"mount source and disk_image require cladefs-snap://fsnap-ID[/relative/path] from hotbed falsim mount",
			);
		}
		mounts.add(source.split("/", 3).join("/"));
	};
	for (const nodes of [parsed?.nodes, parsed?.spec?.nodes]) {
		if (!Array.isArray(nodes)) continue;
		for (const n of nodes) {
			if (typeof n?.root === "string" && n.root.startsWith("cladefs-snap://")) roots.add(n.root);
			if (n?.disk_image != null) addMount(n.disk_image);
			if (n?.mounts !== undefined) {
				if (!Array.isArray(n.mounts))
					throw hotbedError(ErrorCode.InvalidArgs, "node.mounts must be an array");
				for (const m of n.mounts) addMount(m?.source);
			}
		}
	}
	return { roots, mounts, refs: [...new Set([...roots, ...mounts])] };
}
