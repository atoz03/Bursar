// Checks src/lib/zhToEn.dict.ts against the Chinese strings in src and tests
// translateChineseText. Run from web/: node scripts/check-ui-translations.mjs
// Exits 1 if a string has no English, an entry is malformed, or a test fails.
import { readFileSync, readdirSync, statSync } from "node:fs";
import { extname, relative, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { babelParse, parse as parseSfc, walk } from "vue/compiler-sfc";

export const webRoot = fileURLToPath(new URL("..", import.meta.url));
const sourceRoot = resolve(webRoot, "src");
export const dictionaryPath = resolve(sourceRoot, "lib/zhToEn.dict.ts");

// Shown as written in both languages: the label of the switch back to Chinese.
const KEEP_CHINESE = new Set(["中"]);
const CJK = /[\u3400-\u9fff]/u;
const ZERO_WIDTH = /[\u200b-\u200d\u2060\ufeff]/u;
const ELEMENT = 1;
const TEXT = 2;
const COMMENT = 3;
const INTERPOLATION = 5;
const ATTRIBUTE = 6;
const DIRECTIVE = 7;
// As in src/lib/domTranslator.ts: text in these tags stays as written, and nothing
// inside translate="no" or .md-body (user-written markdown) is translated.
const KEEP_TEXT_TAGS = new Set(["script", "style", "code", "pre", "textarea"]);

export const normalize = (text) => text.replace(/\s+/g, " ").trim();

const joinTemplate = (literals, names) =>
  literals.map((literal, index) => (index < names.length ? `${literal}\${${normalize(names[index])}}` : literal)).join("");

function sourceFiles(directory) {
  return readdirSync(directory)
    .sort()
    .flatMap((name) => {
      const path = resolve(directory, name);
      if (statSync(path).isDirectory()) return sourceFiles(path);
      return [".vue", ".ts"].includes(extname(path)) ? [path] : [];
    });
}

function parseScript(code) {
  return babelParse(code, { sourceType: "module", plugins: ["typescript"] });
}

function collectLiterals(ast, code, add) {
  walk(ast, {
    enter(node) {
      if (node.type === "StringLiteral") {
        add(node.value, node.value, code.slice(node.start + 1, node.end - 1));
      } else if (node.type === "TemplateLiteral") {
        const literals = node.quasis.map((quasi) => quasi.value.cooked ?? quasi.value.raw);
        const names = node.expressions.map((expression) => code.slice(expression.start, expression.end));
        add(joinTemplate(literals, names), literals.join(""), code.slice(node.start + 1, node.end - 1));
      }
    },
  });
}

function collectExpression(source, file, add) {
  // Directive values are expressions, except v-on handlers, which may be statements.
  for (const code of [`(${source}\n)`, source]) {
    let ast;
    try {
      ast = parseScript(code);
    } catch {
      continue;
    }
    collectLiterals(ast, code, add);
    return;
  }
  throw new Error(`${file}: cannot parse template expression ${JSON.stringify(source)}`);
}

function collectChildren(children, file, add, scope) {
  // Adjacent text and {{ }} render as one text node, so they form one string.
  let group = null;
  const flush = () => {
    if (group && scope === "translate") add(joinTemplate(group.literals, group.names), group.literals.join(""), group.raw);
    group = null;
  };
  for (const node of children) {
    if (node.type === TEXT || node.type === INTERPOLATION) {
      group ??= { literals: [""], names: [], raw: "" };
      group.raw += node.loc.source;
      if (node.type === TEXT) {
        group.literals[group.literals.length - 1] += node.content;
      } else {
        group.names.push(node.content.content);
        group.literals.push("");
        collectExpression(node.content.content, file, add);
      }
    } else if (node.type !== COMMENT) {
      flush();
      if (node.type === ELEMENT) collectElement(node, file, add, scope);
    }
  }
  flush();
}

function collectElement(element, file, add, scope = "translate") {
  const staticValue = (name) => element.props.find((prop) => prop.type === ATTRIBUTE && prop.name === name)?.value?.content ?? "";
  if (staticValue("translate") === "no" || /(^|\s)md-body(\s|$)/.test(staticValue("class"))) scope = "skip";
  for (const prop of element.props) {
    if (prop.type === ATTRIBUTE) {
      if (prop.value && scope !== "skip") add(prop.value.content, prop.value.content, prop.value.content);
    } else if (prop.type === DIRECTIVE && prop.exp && prop.name !== "slot") {
      const source = prop.name === "for" ? prop.exp.content.replace(/^[\s\S]*?\s(?:in|of)\s/, "") : prop.exp.content;
      collectExpression(source, file, add);
    }
  }
  const childScope = scope === "translate" && KEEP_TEXT_TAGS.has(element.tag) ? "attributes" : scope;
  collectChildren(element.children, file, add, childScope);
}

// Every string under src that contains Chinese, keyed as in the dictionary: whitespace
// collapsed, `${…}` for each value. Template keys need Chinese outside the values.
export function collectUiStrings() {
  const found = new Map();
  for (const path of sourceFiles(sourceRoot)) {
    if (path === dictionaryPath) continue;
    const file = relative(webRoot, path);
    const add = (key, literalText, raw) => {
      if (!CJK.test(literalText)) return;
      const text = normalize(key);
      let entry = found.get(text);
      if (!entry) found.set(text, (entry = { files: new Set(), raws: new Set() }));
      entry.files.add(file);
      entry.raws.add(raw);
    };
    const source = readFileSync(path, "utf8");
    if (path.endsWith(".ts")) {
      collectLiterals(parseScript(source), source, add);
      continue;
    }
    const { descriptor, errors } = parseSfc(source, { filename: file });
    if (errors.length) throw new Error(`${file}: ${errors[0].message}`);
    for (const block of [descriptor.script, descriptor.scriptSetup]) {
      if (block) collectLiterals(parseScript(block.content), block.content, add);
    }
    if (descriptor.template?.ast) collectChildren(descriptor.template.ast.children, file, add, "translate");
  }
  return found;
}

export function readDictionary(path = dictionaryPath) {
  const code = readFileSync(path, "utf8");
  const entries = [];
  walk(parseScript(code), {
    enter(node) {
      if (node.type !== "ObjectExpression") return;
      for (const property of node.properties) {
        const line = property.loc.start.line;
        if (property.type !== "ObjectProperty" || property.key.type !== "StringLiteral" || property.value.type !== "StringLiteral") {
          throw new Error(`${relative(webRoot, path)}:${line}: entries must be "key": "value"`);
        }
        entries.push({ key: property.key.value, value: property.value.value, line });
      }
      this.skip();
    },
  });
  return entries;
}

async function loadRuntime() {
  const { createServer } = await import("vite");
  const server = await createServer({
    configFile: false,
    root: webRoot,
    logLevel: "error",
    appType: "custom",
    server: { middlewareMode: true, hmr: false, watch: null },
  });
  try {
    return await server.ssrLoadModule("/src/lib/zhToEn.ts");
  } finally {
    await server.close();
  }
}

function fill(template, values) {
  return template.literals.map((literal, index) => (index < template.names.length ? literal + values[index] : literal)).join("");
}

async function main() {
  const errors = [];
  const fail = (message) => errors.push(message);
  const found = collectUiStrings();
  const entries = readDictionary();
  const runtime = await loadRuntime();
  const { splitTemplate, translateChineseText: translate } = runtime;

  const dictionary = new Map();
  for (const { key, value, line } of entries) {
    const where = `zhToEn.dict.ts:${line} ${JSON.stringify(key)}`;
    if (dictionary.has(key)) fail(`${where}: duplicate key`);
    dictionary.set(key, value);
    if (key !== normalize(key)) fail(`${where}: key is not whitespace-collapsed`);
    if (value !== normalize(value)) fail(`${where}: English has extra whitespace`);
    if (!value) fail(`${where}: English is empty`);
    if (ZERO_WIDTH.test(key + value)) fail(`${where}: zero-width character`);
    const source = splitTemplate(key);
    const target = splitTemplate(value);
    if (!source || !target) {
      fail(`${where}: unbalanced \${…}`);
      continue;
    }
    if (CJK.test(target.literals.join(""))) fail(`${where}: English still contains Chinese: ${JSON.stringify(value)}`);
    if ([...source.names].sort().join("\n") !== [...target.names].sort().join("\n")) {
      fail(`${where}: English must use the same \${…} values: ${JSON.stringify(value)}`);
    }
  }

  const missing = [...found.keys()].filter((key) => !dictionary.has(key) && !KEEP_CHINESE.has(key)).sort();
  const stale = [...dictionary.keys()].filter((key) => !found.has(key)).sort();
  for (const key of missing) fail(`no English for ${JSON.stringify(key)} (${[...found.get(key).files].join(", ")})`);

  const expect = (input, expected, label) => {
    const actual = translate(input);
    if (actual !== expected) fail(`${label}: ${JSON.stringify(input)} gave ${JSON.stringify(actual)}, expected ${JSON.stringify(expected)}`);
  };

  // Each entry translates as written, and surrounding whitespace is kept.
  let templateCount = 0;
  for (const [key, value] of dictionary) {
    const source = splitTemplate(key);
    const target = splitTemplate(value);
    if (!source || !target) continue;
    if (source.names.length === 0) {
      expect(key, value, "exact");
      expect(`\n    ${key} `, `\n    ${value} `, "whitespace");
      continue;
    }
    templateCount += 1;
    // Values are carried over unchanged, Chinese ones included. One expression used
    // twice has one value.
    for (const sample of [(index) => `V${index}`, (index) => `王小明${index}`]) {
      const byName = new Map();
      for (const name of source.names) if (!byName.has(name)) byName.set(name, sample(byName.size));
      const values = (names) => names.map((name) => byName.get(name));
      expect(fill(source, values(source.names)), fill(target, values(target.names)), "template");
    }
  }

  // Text the dictionary does not cover comes back unchanged.
  for (const text of ["王小明", "张开", "欧阳有为", "  李四\n", "这段说明没有收录在词典里。", "GPU 0（空闲）", "", "   ", "（GPU）"]) {
    expect(text, text, "unmatched");
  }
  expect("、", ", ", "punctuation");
  expect("）：", "): ", "punctuation");
  for (const [key, value] of dictionary) {
    if (CJK.test(value) && !key.includes("${")) fail(`${JSON.stringify(key)}: English output still contains Chinese`);
  }

  console.log(
    `${found.size} Chinese strings in src (${KEEP_CHINESE.size} kept in Chinese), ${dictionary.size} dictionary entries ` +
      `(${templateCount} with values), ${missing.length} missing, ${stale.length} unused.`,
  );
  if (stale.length && process.argv.includes("--verbose")) for (const key of stale) console.log(`unused: ${JSON.stringify(key)}`);
  if (errors.length) {
    for (const message of errors) console.error(message);
    console.error(`${errors.length} problem(s).`);
    process.exit(1);
  }
  console.log("OK");
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) await main();
