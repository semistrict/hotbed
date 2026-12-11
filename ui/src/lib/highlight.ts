// Syntax highlighting for scripts and review diff hunks. Loaded lazily (see
// useHighlighter) so the grammars stay out of the main bundle.
//
// Shiki's JavaScript regex engine, not its Oniguruma WASM one: the cockpit's
// CSP has no 'wasm-unsafe-eval'. The CSS-variables theme colors tokens with
// --shiki-* variables that styles.css maps onto the cockpit's own palette, so
// light and dark mode need no second pass.

import { createCssVariablesTheme, createHighlighterCoreSync } from "shiki/core";
import { createJavaScriptRegexEngine } from "shiki/engine/javascript";
import c from "shiki/langs/c.mjs";
import cpp from "shiki/langs/cpp.mjs";
import css from "shiki/langs/css.mjs";
import docker from "shiki/langs/docker.mjs";
import go from "shiki/langs/go.mjs";
import html from "shiki/langs/html.mjs";
import javascript from "shiki/langs/javascript.mjs";
import json from "shiki/langs/json.mjs";
import jsx from "shiki/langs/jsx.mjs";
import make from "shiki/langs/make.mjs";
import markdown from "shiki/langs/markdown.mjs";
import nix from "shiki/langs/nix.mjs";
import proto from "shiki/langs/proto.mjs";
import python from "shiki/langs/python.mjs";
import rust from "shiki/langs/rust.mjs";
import shellscript from "shiki/langs/shellscript.mjs";
import sql from "shiki/langs/sql.mjs";
import toml from "shiki/langs/toml.mjs";
import tsx from "shiki/langs/tsx.mjs";
import typescript from "shiki/langs/typescript.mjs";
import yaml from "shiki/langs/yaml.mjs";
import type { ScriptLanguage } from "./command";
import { embeddedScripts, type EmbeddedScript } from "./shell";

export { formatOneLiner } from "./shell";

export interface Token {
  readonly content: string;
  readonly color?: string;
  /** Shiki's FontStyle bit set: 1 italic, 2 bold, 4 underline. */
  readonly fontStyle?: number;
}

const theme = createCssVariablesTheme({ name: "cockpit", variablePrefix: "--shiki-", fontStyle: true });

const highlighter = createHighlighterCoreSync({
  themes: [theme],
  langs: [
    shellscript,
    python,
    go,
    typescript,
    tsx,
    javascript,
    jsx,
    rust,
    proto,
    sql,
    json,
    yaml,
    toml,
    css,
    html,
    markdown,
    c,
    cpp,
    make,
    docker,
    nix,
  ],
  engine: createJavaScriptRegexEngine(),
});

const GRAMMAR: Record<ScriptLanguage, string> = { bash: "shellscript", python: "python" };

const CODE_GRAMMARS: Record<string, string> = {
  go: "go",
  ts: "typescript",
  typescript: "typescript",
  tsx: "tsx",
  js: "javascript",
  javascript: "javascript",
  jsx: "jsx",
  rust: "rust",
  rs: "rust",
  python: "python",
  py: "python",
  proto: "proto",
  sql: "sql",
  json: "json",
  yaml: "yaml",
  yml: "yaml",
  toml: "toml",
  css: "css",
  html: "html",
  markdown: "markdown",
  md: "markdown",
  bash: "shellscript",
  sh: "shellscript",
  c: "c",
  cpp: "cpp",
  makefile: "make",
  dockerfile: "docker",
  nix: "nix",
};

interface Style {
  readonly color?: string;
  readonly fontStyle?: number;
}

/** Tokens per line; a shell script's embedded scripts are highlighted in their own languages. */
export function highlight(code: string, language: ScriptLanguage): Token[][] {
  // One style per character, so an embedded script can repaint its span.
  const styles = Array.from<Style | undefined>({ length: code.length });
  for (const t of tokenize(code, GRAMMAR[language])) styles.fill(t, t.offset, t.offset + t.content.length);
  // embeddedScripts lists a nested script after the one holding it, so inner ones paint last.
  if (language === "bash") for (const script of embeddedScripts(code)) paint(styles, script);
  return splitLines(code, styles);
}

/** Syntax-highlight arbitrary source lines for review diff hunks; falls back to plain tokens when language is unknown. */
export function highlightLines(code: string, language: string): Token[][] {
  const grammar = CODE_GRAMMARS[language.toLowerCase()];
  if (!grammar) {
    return code.split("\n").map((content) => [{ content }]);
  }
  try {
    return highlighter.codeToTokens(code, { lang: grammar, theme: "cockpit" }).tokens.map((line) =>
      line.map((t) => ({
        content: t.content,
        ...(t.color ? { color: t.color } : {}),
        ...(t.fontStyle ? { fontStyle: t.fontStyle } : {}),
      })),
    );
  } catch {
    return code.split("\n").map((content) => [{ content }]);
  }
}

function tokenize(code: string, grammar: string): Array<{ offset: number; content: string } & Style> {
  return highlighter.codeToTokens(code, { lang: grammar, theme: "cockpit" }).tokens.flat();
}

function paint(styles: Array<Style | undefined>, script: EmbeddedScript) {
  for (const t of tokenize(script.text, GRAMMAR[script.language])) {
    if (t.content === "") continue;
    styles.fill(t, script.starts[t.offset], script.ends[t.offset + t.content.length - 1]);
  }
}

function splitLines(code: string, styles: ReadonlyArray<Style | undefined>): Token[][] {
  const lines: Token[][] = [];
  let start = 0;
  for (const lineBreak of [...code.matchAll(/\r?\n/g), undefined]) {
    const end = lineBreak?.index ?? code.length;
    const tokens: Token[] = [];
    for (let i = start; i < end; ) {
      const style = styles[i];
      let next = i + 1;
      while (next < end && styles[next]?.color === style?.color && styles[next]?.fontStyle === style?.fontStyle) next++;
      tokens.push({ content: code.slice(i, next), ...(style?.color ? { color: style.color } : {}), ...(style?.fontStyle ? { fontStyle: style.fontStyle } : {}) });
      i = next;
    }
    lines.push(tokens);
    if (lineBreak) start = lineBreak.index + lineBreak[0].length;
  }
  return lines;
}
