import { create } from "@bufbuild/protobuf";
import { RepoFileFingerprintSchema, type RepoFileFingerprint } from "./gen/hotbed/v1/hotbed_pb.ts";
import { ErrorCode, hotbedError } from "./errors.ts";

const MAX_WHEN_FILES = 16;
const MAX_PATTERN_LEN = 120;
const MAX_FP_EXTENSIONS = 256;
const MAX_FP_FILES = 512;
const MAX_FP_DIRS = 256;

/**
 * Normalizes and validates memory `when_files` glob patterns.
 * Patterns are matched against cached RepoFileFingerprints (logical OR):
 *   - "*.blood" / "**\/*.blood" -> extension match
 *   - "fuzz/" / "fuzz/**"      -> top-level directory match
 *   - "Cargo.toml", "wrangler.*", "cf-controller/package.json" -> filename/path glob
 */
export function normalizeWhenFiles(raw: readonly string[]): string[] {
	const out: string[] = [];
	const seen = new Set<string>();
	for (const entry of raw) {
		let p = entry.trim().replaceAll("\\", "/");
		while (p.startsWith("./")) p = p.slice(2);
		while (p.startsWith("**/")) p = p.slice(3);
		if (!p) continue;
		if (p.length > MAX_PATTERN_LEN) {
			throw hotbedError(
				ErrorCode.InvalidArgs,
				`--when-file pattern "${entry}" is longer than ${MAX_PATTERN_LEN} characters`,
			);
		}
		if (p.includes("\0") || p.includes("\n") || p.includes("\r") || p.includes("..")) {
			throw hotbedError(ErrorCode.InvalidArgs, `invalid --when-file pattern "${entry}"`);
		}
		if (p.startsWith("/")) {
			p = p.replace(/^\/+/, "");
			if (!p) continue;
		}
		if (!seen.has(p)) {
			seen.add(p);
			out.push(p);
		}
	}
	if (out.length > MAX_WHEN_FILES) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`too many --when-file patterns (${out.length}); at most ${MAX_WHEN_FILES}`,
		);
	}
	return out;
}

function dedupSorted(items: readonly string[], limit: number, lower = false): string[] {
	const set = new Set<string>();
	for (const raw of items) {
		const v = (lower ? raw.toLowerCase() : raw).trim();
		if (v) set.add(v);
	}
	const sorted = [...set].sort();
	return sorted.length > limit ? sorted.slice(0, limit) : sorted;
}

export function normalizeRepoFingerprint(
	fp: RepoFileFingerprint | undefined,
): RepoFileFingerprint | undefined {
	if (!fp) return undefined;
	const tree = fp.tree.trim();
	const extensions = dedupSorted(
		fp.extensions.map((e) => {
			const clean = e.trim().toLowerCase();
			return clean && !clean.startsWith(".") ? `.${clean}` : clean;
		}),
		MAX_FP_EXTENSIONS,
	);
	const files = dedupSorted(
		fp.files.map((f) =>
			f
				.trim()
				.replaceAll("\\", "/")
				.replace(/^\.\/+/, ""),
		),
		MAX_FP_FILES,
	);
	const dirs = dedupSorted(
		fp.dirs.map((d) =>
			d
				.trim()
				.replaceAll("\\", "/")
				.replace(/^\/+|\/+$/g, ""),
		),
		MAX_FP_DIRS,
	);
	if (!tree && extensions.length === 0 && files.length === 0 && dirs.length === 0) {
		return undefined;
	}
	return create(RepoFileFingerprintSchema, { tree, extensions, files, dirs });
}

function strArrayEq(a: readonly string[], b: readonly string[]): boolean {
	if (a.length !== b.length) return false;
	for (let i = 0; i < a.length; i++) {
		if (a[i] !== b[i]) return false;
	}
	return true;
}

export function fingerprintsEqual(
	a: RepoFileFingerprint | undefined,
	b: RepoFileFingerprint | undefined,
): boolean {
	if (!a && !b) return true;
	if (!a || !b) return false;
	if (a.tree && b.tree && a.tree === b.tree) return true;
	// Routine commits change the Git tree SHA without changing extensions,
	// shallow files, or top-level dirs; treat identical sets as unchanged so
	// routine syncs do zero SQLite writes and zero memory-index invalidations.
	return (
		strArrayEq(a.extensions, b.extensions) &&
		strArrayEq(a.files, b.files) &&
		strArrayEq(a.dirs, b.dirs)
	);
}

const globCache = new Map<string, RegExp>();
const MAX_GLOB_CACHE = 256;

function compileGlob(pattern: string): RegExp {
	const cached = globCache.get(pattern);
	if (cached) return cached;
	let src = "^";
	for (let i = 0; i < pattern.length; i++) {
		const ch = pattern[i];
		if (ch === "*") {
			if (pattern[i + 1] === "*") {
				while (pattern[i + 1] === "*") i++;
				if (pattern[i + 1] === "/") {
					i++;
					src += "(?:.*/)?";
				} else {
					src += ".*";
				}
			} else {
				src += "[^/]*";
			}
		} else if (ch === "?") {
			src += "[^/]";
		} else if (/[.+^${}()|[\]\\]/.test(ch)) {
			src += `\\${ch}`;
		} else {
			src += ch;
		}
	}
	src += "$";
	const re = new RegExp(src);
	if (globCache.size >= MAX_GLOB_CACHE) {
		globCache.clear();
	}
	globCache.set(pattern, re);
	return re;
}

/** Deterministic path-glob matcher supporting `*`, `?`, and `**` (case-sensitive). */
export function globMatch(pattern: string, value: string): boolean {
	return compileGlob(pattern).test(value);
}

/**
 * Matches a single normalized `when_files` pattern against one repo's cached
 * `RepoFileFingerprint`.
 */
export function patternMatchesFingerprint(pattern: string, fp: RepoFileFingerprint): boolean {
	// 1. Pure extension glob: "*.blood" (case-insensitive extension lookup).
	if (
		pattern.startsWith("*.") &&
		!pattern.includes("/") &&
		!pattern.slice(2).includes("*") &&
		!pattern.slice(2).includes("?")
	) {
		const wantExt = pattern.slice(1).toLowerCase();
		if (fp.extensions.includes(wantExt)) return true;
		// Also check filenames (e.g. "*.d.ts" multi-dot suffix).
		const lowerExt = wantExt;
		for (const f of fp.files) {
			if (f.toLowerCase().endsWith(lowerExt)) return true;
		}
		return false;
	}

	// 2. Top-level directory prefix: "fuzz/" or "fuzz/**".
	if (pattern.endsWith("/") || pattern.endsWith("/**")) {
		const dirPattern = pattern.endsWith("/**") ? pattern.slice(0, -3) : pattern.slice(0, -1);
		if (dirPattern && !dirPattern.includes("/")) {
			for (const d of fp.dirs) {
				if (globMatch(dirPattern, d)) return true;
			}
			const prefix = `${dirPattern}/`;
			for (const f of fp.files) {
				if (f.startsWith(prefix)) return true;
			}
			return false;
		}
	}

	// 3. Basename or shallow path glob against `fp.files` (and `fp.dirs` if no slash).
	const hasSlash = pattern.includes("/");
	for (const f of fp.files) {
		if (globMatch(pattern, f)) return true;
		if (!hasSlash) {
			const slash = f.lastIndexOf("/");
			if (slash >= 0 && globMatch(pattern, f.slice(slash + 1))) return true;
		}
	}
	if (!hasSlash) {
		for (const d of fp.dirs) {
			if (globMatch(pattern, d)) return true;
		}
	}
	return false;
}

/**
 * Returns true when a memory's `when_files` filter matches at least one repo
 * in the project (or when `when_files` is empty). Fails closed when `when_files`
 * is non-empty and the project has no cached repo fingerprints yet.
 */
export function whenFilesMatchProject(
	whenFiles: readonly string[] | undefined,
	fingerprints: readonly RepoFileFingerprint[],
): boolean {
	if (!whenFiles || whenFiles.length === 0) return true;
	if (fingerprints.length === 0) return false;
	for (const pattern of whenFiles) {
		for (const fp of fingerprints) {
			if (patternMatchesFingerprint(pattern, fp)) return true;
		}
	}
	return false;
}
