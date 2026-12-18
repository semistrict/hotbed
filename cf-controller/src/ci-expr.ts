// Zero-dependency GitHub Actions job-level `if:` expression evaluator for the
// Cloudflare Worker controller. Evaluates job conditions before workspace
// creation / node placement so skipped jobs consume zero worker resources
// (board #16994). Any unsupported syntax or unknown context returns `null`
// (indeterminate) so the job falls back to in-guest worker evaluation rather
// than being falsely skipped.

export interface JobIfContext {
	github: {
		event_name: string;
		ref: string;
		ref_name: string;
		sha: string;
		actor: string;
		repository: string;
		workflow: string;
	};
	needs: Record<string, { result: string; outputs: Record<string, string> }>;
	matrix: Record<string, unknown>;
	env: Record<string, string>;
	inputs: Record<string, unknown>;
	upstreamFailed: boolean;
	upstreamCancelled: boolean;
	upstreamSkipped?: boolean;
}

class IndeterminateError extends Error {
	constructor(reason: string) {
		super(reason);
		this.name = "IndeterminateError";
	}
}

type TokKind =
	| "str"
	| "num"
	| "ident"
	| "op"
	| "lparen"
	| "rparen"
	| "lbrack"
	| "rbrack"
	| "dot"
	| "comma"
	| "eof";

interface Token {
	kind: TokKind;
	value: string;
}

function tokenize(src: string): Token[] {
	const toks: Token[] = [];
	let i = 0;
	const n = src.length;
	while (i < n) {
		const ch = src[i];
		if (ch === " " || ch === "\t" || ch === "\r" || ch === "\n") {
			i++;
			continue;
		}
		if (ch === "'") {
			let s = "";
			i++;
			let closed = false;
			while (i < n) {
				if (src[i] === "'") {
					if (i + 1 < n && src[i + 1] === "'") {
						s += "'";
						i += 2;
						continue;
					}
					i++;
					closed = true;
					break;
				}
				s += src[i++];
			}
			if (!closed) throw new IndeterminateError("unterminated string literal");
			toks.push({ kind: "str", value: s });
			continue;
		}
		const two = src.slice(i, i + 2);
		if (
			two === "&&" ||
			two === "||" ||
			two === "==" ||
			two === "!=" ||
			two === "<=" ||
			two === ">="
		) {
			toks.push({ kind: "op", value: two });
			i += 2;
			continue;
		}
		if (ch === "!" || ch === "<" || ch === ">") {
			toks.push({ kind: "op", value: ch });
			i++;
			continue;
		}
		if (ch === "(") {
			toks.push({ kind: "lparen", value: ch });
			i++;
			continue;
		}
		if (ch === ")") {
			toks.push({ kind: "rparen", value: ch });
			i++;
			continue;
		}
		if (ch === "[") {
			toks.push({ kind: "lbrack", value: ch });
			i++;
			continue;
		}
		if (ch === "]") {
			toks.push({ kind: "rbrack", value: ch });
			i++;
			continue;
		}
		if (ch === ".") {
			toks.push({ kind: "dot", value: ch });
			i++;
			continue;
		}
		if (ch === ",") {
			toks.push({ kind: "comma", value: ch });
			i++;
			continue;
		}
		if (
			(ch >= "0" && ch <= "9") ||
			(ch === "-" && i + 1 < n && src[i + 1] >= "0" && src[i + 1] <= "9")
		) {
			let j = i + (ch === "-" ? 1 : 0);
			while (j < n && src[j] >= "0" && src[j] <= "9") j++;
			if (j < n && src[j] === "." && j + 1 < n && src[j + 1] >= "0" && src[j + 1] <= "9") {
				j++;
				while (j < n && src[j] >= "0" && src[j] <= "9") j++;
			}
			toks.push({ kind: "num", value: src.slice(i, j) });
			i = j;
			continue;
		}
		if ((ch >= "a" && ch <= "z") || (ch >= "A" && ch <= "Z") || ch === "_") {
			let j = i + 1;
			while (
				j < n &&
				((src[j] >= "a" && src[j] <= "z") ||
					(src[j] >= "A" && src[j] <= "Z") ||
					(src[j] >= "0" && src[j] <= "9") ||
					src[j] === "_" ||
					src[j] === "-")
			) {
				j++;
			}
			toks.push({ kind: "ident", value: src.slice(i, j) });
			i = j;
			continue;
		}
		throw new IndeterminateError(`unexpected character: ${ch}`);
	}
	toks.push({ kind: "eof", value: "" });
	return toks;
}

function toBool(v: unknown): boolean {
	if (v === null || v === undefined || v === false || v === "" || v === 0) return false;
	if (typeof v === "number" && Number.isNaN(v)) return false;
	return true;
}

function toStr(v: unknown): string {
	if (v === null || v === undefined) return "";
	if (typeof v === "string") return v;
	if (typeof v === "boolean" || typeof v === "number") return String(v);
	return JSON.stringify(v);
}

function toNum(v: unknown): number {
	if (v === null || v === undefined || v === "" || v === false) return 0;
	if (v === true) return 1;
	if (typeof v === "number") return v;
	if (typeof v === "string") {
		const trimmed = v.trim();
		if (trimmed === "") return 0;
		const parsed = Number(trimmed);
		return Number.isNaN(parsed) ? Number.NaN : parsed;
	}
	return Number.NaN;
}

function ghaEqual(a: unknown, b: unknown): boolean {
	if (a === null || a === undefined) a = "";
	if (b === null || b === undefined) b = "";
	if (typeof a === "string" && typeof b === "string") {
		return a.toLowerCase() === b.toLowerCase();
	}
	if (typeof a === "boolean" && typeof b === "boolean") {
		return a === b;
	}
	if (typeof a === "number" && typeof b === "number") {
		return a === b;
	}
	return toNum(a) === toNum(b);
}

function lookupCaseInsensitive(obj: unknown, key: string): unknown {
	if (obj === null || obj === undefined || typeof obj !== "object") return "";
	if (Array.isArray(obj)) {
		const idx = Number.parseInt(key, 10);
		return Number.isFinite(idx) && idx >= 0 && idx < obj.length ? obj[idx] : "";
	}
	const rec = obj as Record<string, unknown>;
	if (Object.prototype.hasOwnProperty.call(rec, key)) return rec[key];
	const lower = key.toLowerCase();
	for (const k of Object.keys(rec)) {
		if (k.toLowerCase() === lower) return rec[k];
	}
	return "";
}

class Parser {
	private pos = 0;
	hasExplicitStatusCheck = false;

	constructor(
		private readonly toks: Token[],
		private readonly ctx: JobIfContext,
	) {}

	private peek(): Token {
		return this.toks[this.pos] ?? { kind: "eof", value: "" };
	}

	private next(): Token {
		const t = this.peek();
		if (this.pos < this.toks.length) this.pos++;
		return t;
	}

	parse(): unknown {
		const val = this.parseOr();
		if (this.peek().kind !== "eof") {
			throw new IndeterminateError(`unexpected token: ${this.peek().value}`);
		}
		return val;
	}

	private parseOr(): unknown {
		let left = this.parseAnd();
		while (this.peek().kind === "op" && this.peek().value === "||") {
			this.next();
			const right = this.parseAnd();
			left = toBool(left) ? left : right;
		}
		return left;
	}

	private parseAnd(): unknown {
		let left = this.parseEquality();
		while (this.peek().kind === "op" && this.peek().value === "&&") {
			this.next();
			const right = this.parseEquality();
			left = toBool(left) ? right : left;
		}
		return left;
	}

	private parseEquality(): unknown {
		let left = this.parseRelational();
		while (
			this.peek().kind === "op" &&
			(this.peek().value === "==" || this.peek().value === "!=")
		) {
			const op = this.next().value;
			const right = this.parseRelational();
			const eq = ghaEqual(left, right);
			left = op === "==" ? eq : !eq;
		}
		return left;
	}

	private parseRelational(): unknown {
		let left = this.parseUnary();
		while (
			this.peek().kind === "op" &&
			(this.peek().value === "<" ||
				this.peek().value === "<=" ||
				this.peek().value === ">" ||
				this.peek().value === ">=")
		) {
			const op = this.next().value;
			const right = this.parseUnary();
			const a = toNum(left);
			const b = toNum(right);
			if (op === "<") left = a < b;
			else if (op === "<=") left = a <= b;
			else if (op === ">") left = a > b;
			else left = a >= b;
		}
		return left;
	}

	private parseUnary(): unknown {
		if (this.peek().kind === "op" && this.peek().value === "!") {
			this.next();
			return !toBool(this.parseUnary());
		}
		return this.parsePostfix();
	}

	private lookupProp(obj: unknown, key: string): unknown {
		const res = lookupCaseInsensitive(obj, key);
		if (obj === this.ctx.github && res === "") {
			const lower = key.toLowerCase();
			const hasKey = Object.keys(this.ctx.github).some((k) => k.toLowerCase() === lower);
			if (!hasKey) {
				throw new IndeterminateError(`unsupported github context field: github.${key}`);
			}
		}
		return res;
	}

	private parsePostfix(): unknown {
		let val = this.parsePrimary();
		for (;;) {
			if (this.peek().kind === "dot") {
				this.next();
				const prop = this.next();
				if (prop.kind !== "ident") {
					throw new IndeterminateError(`expected property name after '.', got ${prop.value}`);
				}
				val = this.lookupProp(val, prop.value);
				continue;
			}
			if (this.peek().kind === "lbrack") {
				this.next();
				const idx = this.parseOr();
				if (this.next().kind !== "rbrack") {
					throw new IndeterminateError("expected ']'");
				}
				val = this.lookupProp(val, toStr(idx));
				continue;
			}
			break;
		}
		return val;
	}

	private parsePrimary(): unknown {
		const t = this.peek();
		if (t.kind === "str") {
			this.next();
			return t.value;
		}
		if (t.kind === "num") {
			this.next();
			return Number(t.value);
		}
		if (t.kind === "lparen") {
			this.next();
			const val = this.parseOr();
			if (this.next().kind !== "rparen") {
				throw new IndeterminateError("expected ')'");
			}
			return val;
		}
		if (t.kind === "ident") {
			this.next();
			const lower = t.value.toLowerCase();
			if (this.peek().kind === "lparen") {
				this.next();
				const args: unknown[] = [];
				if (this.peek().kind !== "rparen") {
					for (;;) {
						args.push(this.parseOr());
						if (this.peek().kind === "comma") {
							this.next();
							continue;
						}
						break;
					}
				}
				if (this.next().kind !== "rparen") {
					throw new IndeterminateError(`expected ')' after ${t.value}(...)`);
				}
				return this.callFunc(lower, args);
			}
			if (lower === "true") return true;
			if (lower === "false") return false;
			if (lower === "null") return null;
			if (lower === "github") return this.ctx.github;
			if (lower === "needs") return this.ctx.needs;
			if (lower === "matrix") return this.ctx.matrix;
			if (lower === "env") return this.ctx.env;
			if (lower === "inputs") return this.ctx.inputs;
			throw new IndeterminateError(`unsupported context identifier: ${t.value}`);
		}
		throw new IndeterminateError(`unexpected token: ${t.value || "EOF"}`);
	}

	private callFunc(name: string, args: unknown[]): unknown {
		switch (name) {
			case "always":
				this.hasExplicitStatusCheck = true;
				return true;
			case "success":
				this.hasExplicitStatusCheck = true;
				return !this.ctx.upstreamFailed && !this.ctx.upstreamCancelled && !this.ctx.upstreamSkipped;
			case "failure":
				this.hasExplicitStatusCheck = true;
				return this.ctx.upstreamFailed;
			case "cancelled":
				this.hasExplicitStatusCheck = true;
				return this.ctx.upstreamCancelled;
			case "contains": {
				const haystack = args[0];
				const needle = args[1];
				if (Array.isArray(haystack)) {
					return haystack.some((item) => ghaEqual(item, needle));
				}
				return toStr(haystack).toLowerCase().includes(toStr(needle).toLowerCase());
			}
			case "startswith":
				return toStr(args[0]).toLowerCase().startsWith(toStr(args[1]).toLowerCase());
			case "endswith":
				return toStr(args[0]).toLowerCase().endsWith(toStr(args[1]).toLowerCase());
			case "tojson":
				return JSON.stringify(args[0] ?? null);
			case "fromjson":
				try {
					return JSON.parse(toStr(args[0]));
				} catch {
					throw new IndeterminateError("fromJSON failed");
				}
			default:
				throw new IndeterminateError(`unsupported function: ${name}`);
		}
	}
}

function unwrapExpr(raw: string): string {
	let s = raw.trim();
	if (s.startsWith("${{") && s.endsWith("}}")) {
		const inner = s.slice(3, -2);
		if (!inner.includes("${{") && !inner.includes("}}")) {
			s = inner.trim();
		}
	}
	return s;
}

/**
 * Evaluates a GitHub Actions expression and returns its raw value (array,
 * object, string, number, boolean, or null). Returns `undefined` when the
 * expression uses unsupported syntax/context or fails to parse.
 */
export function evalExprValue(rawExpr: string, ctx: JobIfContext): unknown {
	const expr = unwrapExpr(rawExpr);
	if (!expr || expr.includes("${{")) {
		return undefined;
	}
	try {
		const toks = tokenize(expr);
		const parser = new Parser(toks, ctx);
		return parser.parse();
	} catch {
		return undefined;
	}
}

/**
 * Evaluates a string that may contain one or more `${{ ... }}` expressions
 * (e.g. `concurrency.group: ci-${{ github.ref }}`). Returns `null` if any
 * embedded expression is indeterminate.
 */
export function evalExprTemplate(raw: string, ctx: JobIfContext): string | null {
	if (!raw.includes("${{")) return raw;
	let out = "";
	let pos = 0;
	while (pos < raw.length) {
		const start = raw.indexOf("${{", pos);
		if (start < 0) {
			out += raw.slice(pos);
			break;
		}
		out += raw.slice(pos, start);
		const end = raw.indexOf("}}", start + 3);
		if (end < 0) return null;
		const expr = raw.slice(start + 3, end).trim();
		const val = evalExprValue(expr, ctx);
		if (val === undefined) return null;
		out +=
			val === null
				? ""
				: typeof val === "string"
					? val
					: typeof val === "number" || typeof val === "boolean"
						? String(val)
						: JSON.stringify(val);
		pos = end + 2;
	}
	return out;
}

/**
 * Evaluates a boolean field that may be a literal boolean or a `${{ ... }}`
 * expression (e.g. `concurrency.cancel-in-progress`). Returns `null` if
 * indeterminate.
 */
export function evalBoolExpr(raw: string | boolean, ctx: JobIfContext): boolean | null {
	if (typeof raw === "boolean") return raw;
	const trimmed = raw.trim();
	if (!trimmed) return false;
	if (trimmed === "true") return true;
	if (trimmed === "false") return false;
	const val = evalExprValue(trimmed, ctx);
	if (val === undefined) return null;
	return toBool(val);
}

/**
 * Evaluates a GitHub Actions job-level `if:` condition.
 *
 * Returns `true` if the job should run, `false` if it should be skipped, or
 * `null` if the expression uses syntax or context the controller cannot
 * evaluate statically (caller should fall back to in-guest evaluation).
 */
export function evalJobIf(rawIf: string, ctx: JobIfContext): boolean | null {
	const expr = unwrapExpr(rawIf);
	const upstreamNotSuccess =
		ctx.upstreamFailed || ctx.upstreamCancelled || Boolean(ctx.upstreamSkipped);
	if (!expr) {
		return !upstreamNotSuccess;
	}
	if (expr.includes("${{")) {
		// Mixed literal + interpolation string; let the guest runner evaluate it.
		return null;
	}
	try {
		const toks = tokenize(expr);
		const parser = new Parser(toks, ctx);
		const val = parser.parse();
		const cond = toBool(val);
		if (!parser.hasExplicitStatusCheck && upstreamNotSuccess) {
			return false;
		}
		return cond;
	} catch (err) {
		if (err instanceof IndeterminateError) {
			return null;
		}
		return null;
	}
}
