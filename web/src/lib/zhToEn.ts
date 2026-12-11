import { zhToEnDictionary } from "./zhToEn.dict";

// Looks up English for a Chinese UI text in zhToEnDictionary. Keys are source strings
// with whitespace collapsed; `${…}` in a key matches any value, which is carried into
// the English unchanged. A text the dictionary does not cover is returned as it is.

const CJK = /[\u3400-\u9fff]/u;
const CACHE_LIMIT = 5000;
const PUNCTUATION: Record<string, string> = {
  "，": ", ", "、": ", ", "。": ". ", "：": ": ", "；": "; ", "！": "! ", "？": "? ",
  "（": " (", "）": ")", "【": " [", "】": "]", "《": ' "', "》": '"',
};

type Template = {
  pattern: RegExp;
  anchor: string;
  literals: string[];
  order: number[];
  weight: number;
};

export function normalizeUiText(text: string): string {
  return text.replace(/\s+/g, " ").trim();
}

// Splits "共 ${total} 条" into literals ["共 ", " 条"] and names ["total"]. Expressions
// may contain quotes, braces and nested template literals.
export function splitTemplate(text: string): { literals: string[]; names: string[] } | null {
  const literals = [""];
  const names: string[] = [];
  let index = 0;
  while (index < text.length) {
    if (text.startsWith("${", index)) {
      const end = closingBrace(text, index + 2);
      if (end < 0) return null;
      names.push(text.slice(index + 2, end));
      literals.push("");
      index = end + 1;
    } else {
      literals[literals.length - 1] += text[index];
      index += 1;
    }
  }
  return { literals, names };
}

function closingBrace(text: string, start: number): number {
  const stack = ["}"];
  for (let index = start; index < text.length; index += 1) {
    const char = text[index];
    const top = stack[stack.length - 1];
    if (top === "'" || top === '"') {
      if (char === "\\") index += 1;
      else if (char === top) stack.pop();
    } else if (top === "`") {
      if (char === "\\") index += 1;
      else if (char === "`") stack.pop();
      else if (char === "$" && text[index + 1] === "{") {
        stack.push("}");
        index += 1;
      }
    } else if (char === "'" || char === '"' || char === "`") {
      stack.push(char);
    } else if (char === "{") {
      stack.push("}");
    } else if (char === "}") {
      stack.pop();
      if (stack.length === 0) return index;
    }
  }
  return -1;
}

function escapeRegExp(text: string): string {
  return text.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

function compileTemplate(source: string, target: string): Template | null {
  const from = splitTemplate(source);
  const to = splitTemplate(target);
  if (!from || !to || from.names.length === 0) return null;
  const literalText = from.literals.join("");
  if (!CJK.test(literalText)) return null;
  const order = to.names.map((name) => from.names.indexOf(name));
  if (order.some((position) => position < 0)) return null;
  const body = from.literals.map((literal) => escapeRegExp(literal).replace(/ /g, "\\s+")).join("([\\s\\S]*?)");
  const anchor = from.literals.reduce((longest, literal) => (literal.trim().length > longest.length ? literal.trim() : longest), "");
  return { pattern: new RegExp(`^\\s*${body}\\s*$`), anchor, literals: to.literals, order, weight: literalText.length };
}

const exact = new Map<string, string>();
const templates: Template[] = [];
for (const [source, target] of Object.entries(zhToEnDictionary)) {
  if (source.includes("${")) {
    const template = compileTemplate(source, target);
    if (template) templates.push(template);
  } else {
    exact.set(source, target);
  }
}
// The template with the most fixed text wins when several match.
templates.sort((a, b) => b.weight - a.weight);

const cache = new Map<string, string>();

function keepOuterWhitespace(source: string, text: string): string {
  const leading = /^\s*/.exec(source)?.[0] ?? "";
  const trailing = /\s*$/.exec(source)?.[0] ?? "";
  return leading + text + trailing;
}

function translateValue(value: string): string {
  const hit = exact.get(normalizeUiText(value));
  return hit === undefined ? value : keepOuterWhitespace(value, hit);
}

function lookup(text: string): string | undefined {
  const key = normalizeUiText(text);
  const hit = exact.get(key);
  if (hit !== undefined) return hit;
  for (const template of templates) {
    if (!key.includes(template.anchor)) continue;
    const match = template.pattern.exec(text);
    if (!match) continue;
    const values = match.slice(1);
    return template.literals
      .map((literal, index) => (index < template.order.length ? literal + translateValue(values[template.order[index]]) : literal))
      .join("");
  }
  return undefined;
}

// Text made only of Chinese punctuation, such as the "、" between two highlighted words.
function punctuationOnly(text: string): string | undefined {
  let result = "";
  for (const char of text) {
    if (/\s/.test(char)) result += char;
    else if (PUNCTUATION[char] !== undefined) result += PUNCTUATION[char];
    else return undefined;
  }
  return result;
}

export function translateChineseText(text: string): string {
  if (!CJK.test(text)) return punctuationOnly(text) ?? text;
  let result = cache.get(text);
  if (result === undefined) {
    const translated = lookup(text);
    result = translated === undefined ? text : keepOuterWhitespace(text, translated.trim());
    if (cache.size >= CACHE_LIMIT) cache.clear();
    cache.set(text, result);
  }
  return result;
}
