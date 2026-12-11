/** A URL path segment decoded and trimmed, or null when it is malformed. */
export function decodePathSegment(raw: string): string | null {
	try {
		return decodeURIComponent(raw).trim();
	} catch {
		return null;
	}
}

/** s made safe to put in HTML text or a double-quoted attribute. */
export function escapeHtml(s: string): string {
	return s
		.replace(/&/g, "&amp;")
		.replace(/</g, "&lt;")
		.replace(/>/g, "&gt;")
		.replace(/"/g, "&quot;");
}

/** s's first line, trimmed. */
export function firstLine(s: string): string {
	const trimmed = s.trim();
	const nl = trimmed.indexOf("\n");
	return nl >= 0 ? trimmed.slice(0, nl) : trimmed;
}

/** The bytes of s, base64url (RFC 4648 §5) with or without padding. */
export function base64UrlDecode(s: string): Uint8Array {
	const b64 = s.replace(/-/g, "+").replace(/_/g, "/");
	const bin = atob(b64 + "=".repeat((4 - (b64.length % 4)) % 4));
	const out = new Uint8Array(bin.length);
	for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
	return out;
}

const CROCKFORD_ALPHABET = "0123456789abcdefghjkmnpqrstvwxyz";
const CROCKFORD_DECODE = new Map<string, bigint>(
	CROCKFORD_ALPHABET.split("").map((ch, idx) => [ch, BigInt(idx)]),
);

/** Encodes a non-negative integer as lowercase Crockford base32 (CladeFS cell/tenant segments). */
export function encodeCrockfordBase32(n: bigint): string {
	if (n <= 0n) return "0";
	let v = n;
	const chars: string[] = [];
	while (v > 0n) {
		chars.push(CROCKFORD_ALPHABET[Number(v & 31n)]);
		v >>= 5n;
	}
	return chars.reverse().join("");
}

/** Decodes a Crockford base32 segment into a non-negative bigint, or null when malformed. */
export function decodeCrockfordBase32(raw: string): bigint | null {
	const s = raw.trim().toLowerCase();
	if (!s || s.length > 16) return null;
	let out = 0n;
	for (const ch of s) {
		const digit = CROCKFORD_DECODE.get(ch);
		if (digit === undefined) return null;
		out = (out << 5n) | digit;
	}
	return out;
}
