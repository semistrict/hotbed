// Random IDs and names, and content hashes.

import { ErrorCode, hotbedError } from "./errors.ts";

export function bytesToHex(bytes: Uint8Array): string {
	let out = "";
	for (let i = 0; i < bytes.length; i++) {
		out += bytes[i].toString(16).padStart(2, "0");
	}
	return out;
}

export function randomHex(byteLen: number): string {
	const b = new Uint8Array(byteLen);
	crypto.getRandomValues(b);
	return bytesToHex(b);
}

const BASE32_ALPHA = "abcdefghijklmnopqrstuvwxyz234567";

/** Eight random lowercase base32 characters (matching Go's newID()). */
export function newId(): string {
	return randomBase32(8);
}

function randomBase32(chars: number): string {
	const byteLen = Math.ceil((chars * 5) / 8);
	const b = new Uint8Array(byteLen);
	crypto.getRandomValues(b);
	let bits = 0;
	let bitCount = 0;
	let out = "";
	for (let i = 0; i < b.length && out.length < chars; i++) {
		bits = (bits << 8) | b[i];
		bitCount += 8;
		while (bitCount >= 5 && out.length < chars) {
			bitCount -= 5;
			out += BASE32_ALPHA[(bits >>> bitCount) & 31];
		}
	}
	return out;
}

const MAX_COMMAND_DESCRIPTION_LEN = 120;
const MAX_COMMAND_SLUG_LEN = 16;
const COMMAND_SLUG_MIN_WORD_CUT = 8;
const COMMAND_SLUG_SUFFIX_LEN = 4;

/**
 * Convert a command description into a lowercase ASCII hyphenated slug
 * suitable as a command ID prefix (matching Go's worker.CommandSlug).
 */
export function commandSlug(desc: string): string {
	let out = "";
	let prevDash = true;
	for (const ch of desc) {
		const code = ch.charCodeAt(0);
		if (code >= 65 && code <= 90) {
			out += String.fromCharCode(code + 32);
			prevDash = false;
		} else if ((code >= 97 && code <= 122) || (code >= 48 && code <= 57)) {
			out += ch;
			prevDash = false;
		} else if (!prevDash) {
			out += "-";
			prevDash = true;
		}
	}
	let slug = out.replace(/^-+|-+$/g, "");
	if (slug.length > MAX_COMMAND_SLUG_LEN) {
		let cut = slug.slice(0, MAX_COMMAND_SLUG_LEN);
		const idx = cut.lastIndexOf("-");
		if (idx >= COMMAND_SLUG_MIN_WORD_CUT) {
			cut = cut.slice(0, idx);
		}
		slug = cut.replace(/-+$/g, "");
	}
	return slug;
}

/**
 * A command's description as it is kept, "" for none, or why it is refused
 * (matching Go's worker.ValidateDescription).
 */
export function checkCommandDescription(raw: string): string {
	const desc = raw.trim();
	if (!desc) return "";
	if (desc.includes("\n") || desc.includes("\r")) {
		throw hotbedError(ErrorCode.InvalidArgs, "--description must be a single line");
	}
	const runes = Array.from(desc).length;
	if (runes > MAX_COMMAND_DESCRIPTION_LEN) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`--description is ${runes} characters (max ${MAX_COMMAND_DESCRIPTION_LEN}): keep it short`,
		);
	}
	if (!commandSlug(desc)) {
		throw hotbedError(
			ErrorCode.InvalidArgs,
			`--description ${JSON.stringify(desc)} has no letters or digits to build a command ID slug from`,
		);
	}
	return desc;
}

/**
 * Generate a unique command ID. When desc produces a non-empty slug, returns
 * "<slug>-<4 random base32 chars>"; otherwise falls back to newId().
 */
export function newCommandId(desc?: string): string {
	const slug = desc ? commandSlug(desc) : "";
	if (slug) {
		return `${slug}-${randomBase32(COMMAND_SLUG_SUFFIX_LEN)}`;
	}
	return newId();
}

/** A step script's content hash: the first 12 hex digits of its SHA-256. */
export async function stepHash(script: string): Promise<string> {
	const bytes = new TextEncoder().encode(script);
	const digest = await crypto.subtle.digest("SHA-256", bytes);
	return bytesToHex(new Uint8Array(digest)).slice(0, 12);
}

const ADJECTIVES = [
	"able",
	"active",
	"agile",
	"alert",
	"amber",
	"ample",
	"apt",
	"bold",
	"brave",
	"brief",
	"bright",
	"brisk",
	"calm",
	"candid",
	"chief",
	"clean",
	"clear",
	"clever",
	"close",
	"cool",
	"crisp",
	"daring",
	"deft",
	"direct",
	"eager",
	"early",
	"easy",
	"even",
	"exact",
	"fair",
	"fast",
	"fine",
	"firm",
	"fleet",
	"fluent",
	"fond",
	"frank",
	"free",
	"fresh",
	"full",
	"gentle",
	"glad",
	"golden",
	"good",
	"grand",
	"great",
	"hale",
	"happy",
	"hardy",
	"hearty",
	"honest",
	"humble",
	"ideal",
	"intact",
	"jolly",
	"just",
	"keen",
	"kind",
	"known",
	"lively",
	"logical",
	"loyal",
	"lucid",
	"lucky",
	"major",
	"merry",
	"mild",
	"mint",
	"modern",
	"modest",
	"neat",
	"nimble",
	"noble",
	"noted",
	"novel",
	"open",
	"patient",
	"peaceful",
	"plain",
	"polite",
	"prime",
	"prompt",
	"proper",
	"proud",
	"pure",
	"quick",
	"quiet",
	"rapid",
	"rare",
	"ready",
	"real",
	"refined",
	"rich",
	"right",
	"robust",
	"rosy",
	"round",
	"safe",
	"sage",
	"sane",
	"select",
	"serene",
	"sharp",
	"shiny",
	"simple",
	"sincere",
	"sleek",
	"smart",
	"smooth",
	"snug",
	"solid",
	"sound",
	"spare",
	"spry",
	"stable",
	"steady",
	"still",
	"stout",
	"strong",
	"sturdy",
	"subtle",
	"sunny",
	"super",
	"sure",
	"sweet",
	"swift",
	"tidy",
	"timely",
	"true",
	"trusted",
	"upbeat",
	"upright",
	"useful",
	"valid",
	"valued",
	"vast",
	"vital",
	"vivid",
	"warm",
	"well",
	"whole",
	"wise",
	"witty",
	"worthy",
	"young",
	"zesty",
];

const NOUNS = [
	"ant",
	"ape",
	"asp",
	"badger",
	"bass",
	"bat",
	"bear",
	"bee",
	"bison",
	"boar",
	"bobcat",
	"buck",
	"bug",
	"bull",
	"calf",
	"camel",
	"carp",
	"cat",
	"chamois",
	"chimp",
	"clam",
	"cobra",
	"cod",
	"colt",
	"condor",
	"cougar",
	"cow",
	"coyote",
	"crab",
	"crane",
	"crow",
	"cub",
	"deer",
	"dingo",
	"doe",
	"dog",
	"dove",
	"drake",
	"duck",
	"eagle",
	"eel",
	"egret",
	"elk",
	"emu",
	"ermine",
	"falcon",
	"fawn",
	"ferret",
	"finch",
	"fish",
	"flea",
	"fly",
	"foal",
	"fox",
	"frog",
	"gar",
	"gator",
	"gazelle",
	"gecko",
	"gerbil",
	"gibbon",
	"gnat",
	"gnu",
	"goat",
	"goose",
	"gopher",
	"grouse",
	"grub",
	"gull",
	"hare",
	"hawk",
	"hen",
	"heron",
	"hippo",
	"hog",
	"hornet",
	"horse",
	"hound",
	"hyena",
	"ibex",
	"ibis",
	"iguana",
	"impala",
	"jackal",
	"jaguar",
	"jay",
	"joey",
	"kid",
	"kite",
	"kiwi",
	"koala",
	"koi",
	"krill",
	"lamb",
	"lark",
	"leech",
	"lemur",
	"leopard",
	"liger",
	"lion",
	"lizard",
	"llama",
	"loon",
	"louse",
	"lynx",
	"macaw",
	"magpie",
	"mallard",
	"mamba",
	"mantis",
	"mare",
	"marmot",
	"marten",
	"martin",
	"mayfly",
	"mink",
	"minnow",
	"mite",
	"mole",
	"molly",
	"monkey",
	"moose",
	"moth",
	"mouse",
	"mule",
	"mullet",
	"muskrat",
	"mustang",
	"newt",
	"ocelot",
	"oriole",
	"oryx",
	"osprey",
	"otter",
	"owl",
	"ox",
	"oyster",
	"panda",
	"panther",
	"parrot",
	"perch",
	"petrel",
	"pheasant",
	"pig",
	"pigeon",
	"pika",
	"pike",
	"plover",
	"pony",
	"poodle",
	"possum",
	"prawn",
	"puffin",
	"pug",
	"puma",
	"pup",
	"quail",
	"quokka",
	"rabbit",
	"raccoon",
	"ram",
	"rat",
	"raven",
	"ray",
	"rhino",
	"robin",
	"rooster",
	"salmon",
	"sardine",
	"seal",
	"serval",
	"shad",
	"shark",
	"sheep",
	"shrew",
	"shrimp",
	"skink",
	"skunk",
	"sloth",
	"slug",
	"smelt",
	"snail",
	"snake",
	"snipe",
	"sole",
	"sparrow",
	"spider",
	"sponge",
	"squid",
	"stag",
	"stork",
	"stoat",
	"swan",
	"swift",
	"tapir",
	"teal",
	"termite",
	"tern",
	"tetra",
	"thrush",
	"tick",
	"tiger",
	"toad",
	"toucan",
	"trout",
	"tuna",
	"turkey",
	"turtle",
	"urchin",
	"viper",
	"vole",
	"walrus",
	"wasp",
	"weasel",
	"whale",
	"whippet",
	"wolf",
	"wombat",
	"worm",
	"wren",
	"yak",
	"zebra",
];

export function generatePetname(): string {
	const buf = new Uint32Array(2);
	crypto.getRandomValues(buf);
	const adj = ADJECTIVES[buf[0] % ADJECTIVES.length];
	const noun = NOUNS[buf[1] % NOUNS.length];
	return `${adj}-${noun}`;
}
