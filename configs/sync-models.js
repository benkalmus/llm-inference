#!/usr/bin/env bun
// Sync llama-swap model catalog entries into the omp and opencode configs.
//
// Source of truth: configs/llama-swap.yml models that declare `capabilities`
// (in/out/tools/context) and `metadata` (max_tokens, reasoning, thinking).
// Rewrites:
//   - omp models.yml: providers.llama-cpp.models
//   - opencode.json: providers.llama-cpp.models
// Everything else in both files (other providers, settings, comments) is kept.

import { readFileSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const home = homedir();
const paths = {
  source: process.env.LLAMA_SWAP_YML || join(here, "llama-swap.yml"),
  omp: process.env.OMP_MODELS_YML || join(home, "repos/omp-config/omp/.omp/agent/models.yml"),
  opencode: process.env.OPENCODE_JSON || join(home, "repos/opencode-config/opencode/.config/opencode/opencode.json"),
};
const checkOnly = process.argv.includes("--check");

function loadModels() {
  const doc = Bun.YAML.parse(readFileSync(paths.source, "utf8"));
  const models = [];
  for (const [id, m] of Object.entries(doc.models || {})) {
    const caps = m?.capabilities;
    if (!caps || !Array.isArray(caps.in) || !Array.isArray(caps.out) || !caps.out.includes("text")) continue;
    if (!Number.isInteger(caps.context) || caps.context <= 0) continue;
    const meta = m.metadata || {};
    const maxTokens = Number(meta.max_tokens ?? 0);
    const thinking = meta.thinking
      ? {
          mode: meta.thinking.mode || "effort",
          efforts: Array.isArray(meta.thinking.efforts) ? meta.thinking.efforts : [],
          defaultLevel: meta.thinking.defaultLevel,
        }
      : null;
    models.push({
      id,
      name: m.name || id,
      input: caps.in,
      tools: caps.tools !== false,
      context: caps.context,
      maxTokens,
      reasoning: Boolean(thinking) || meta.reasoning === true,
      thinking,
    });
  }
  return models;
}

function yamlScalar(value) {
  return /^[A-Za-z0-9][A-Za-z0-9 .,()+_-]*$/.test(value) ? value : JSON.stringify(value);
}

function renderOmpModels(models) {
  let out = "";
  for (const m of models) {
    out += `      - id: ${m.id}\n`;
    out += `        name: ${yamlScalar(m.name)}\n`;
    out += `        reasoning: ${m.reasoning}\n`;
    out += `        input: [${m.input.join(", ")}]\n`;
    out += `        contextWindow: ${m.context}\n`;
    if (m.maxTokens > 0) out += `        maxTokens: ${m.maxTokens}\n`;
    if (m.thinking) {
      out += "        thinking:\n";
      out += `          mode: ${m.thinking.mode}\n`;
      if (m.thinking.efforts.length > 0) out += `          efforts: [${m.thinking.efforts.join(", ")}]\n`;
      if (m.thinking.defaultLevel) out += `          defaultLevel: ${m.thinking.defaultLevel}\n`;
    }
    out += "        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 }\n";
  }
  return out;
}

function updateOmpModelsYml(text, models) {
  const lines = text.split("\n");
  let start = -1;
  let modelsLine = -1;
  for (let i = 0; i < lines.length; i++) {
    if (/^  llama-cpp:\s*$/.test(lines[i])) {
      start = i;
      break;
    }
  }
  if (start < 0) throw new Error("llama-cpp provider not found in omp models.yml");
  for (let i = start + 1; i < lines.length; i++) {
    if (/^  \S/.test(lines[i]) && !/^  llama-cpp:\s*$/.test(lines[i])) break;
    if (/^    models:\s*$/.test(lines[i])) {
      modelsLine = i;
      break;
    }
  }
  if (modelsLine < 0) throw new Error("models: not found under llama-cpp in omp models.yml");
  let end = modelsLine + 1;
  while (end < lines.length) {
    const line = lines[end];
    if (line.trim() !== "" && /^ {0,4}\S/.test(line)) break;
    end++;
  }
  const before = lines.slice(0, modelsLine + 1).join("\n");
  const after = lines.slice(end).join("\n");
  return before + "\n" + renderOmpModels(models) + (after ? "" : "") + after;
}

function jsoncSkip(text, i) {
  // Skip whitespace and comments starting at i; return index of next significant char.
  while (i < text.length) {
    if (/\s/.test(text[i])) {
      i++;
    } else if (text[i] === "/" && text[i + 1] === "/") {
      i += 2;
      while (i < text.length && text[i] !== "\n") i++;
    } else if (text[i] === "/" && text[i + 1] === "*") {
      i += 2;
      while (i < text.length && !(text[i] === "*" && text[i + 1] === "/")) i++;
      i += 2;
    } else {
      break;
    }
  }
  return i;
}

function findKeyObject(text, key, from = 0, to = text.length) {
  // Find `"key"` then the opening `{` of its value; return index of `{`.
  const needle = JSON.stringify(key);
  let i = from;
  while (i < to) {
    i = jsoncSkip(text, i);
    if (i >= to) break;
    if (text[i] === '"') {
      let j = i + 1;
      while (j < to && text[j] !== '"') {
        if (text[j] === "\\") j++;
        j++;
      }
      if (text.slice(i, j + 1) === needle) {
        let k = jsoncSkip(text, j + 1);
        if (text[k] === ":") {
          k = jsoncSkip(text, k + 1);
          if (text[k] === "{") return k;
        }
      }
      i = j + 1;
    } else {
      i++;
    }
  }
  return -1;
}

function matchingBrace(text, open) {
  // `open` points at `{`; return index of its matching `}`.
  let depth = 0;
  let i = open;
  while (i < text.length) {
    const c = text[i];
    if (c === '"') {
      i++;
      while (i < text.length && text[i] !== '"') {
        if (text[i] === "\\") i++;
        i++;
      }
      i++;
      continue;
    }
    if (c === "/" && text[i + 1] === "/") {
      while (i < text.length && text[i] !== "\n") i++;
      continue;
    }
    if (c === "/" && text[i + 1] === "*") {
      i += 2;
      while (i < text.length && !(text[i] === "*" && text[i + 1] === "/")) i++;
      i += 2;
      continue;
    }
    if (c === "{") depth++;
    else if (c === "}") {
      depth--;
      if (depth === 0) return i;
    }
    i++;
  }
  throw new Error("unbalanced braces");
}

function renderOpencodeModels(models) {
  const entries = [];
  for (const m of models) {
    const caps = {
      tools: m.tools,
      input: m.input,
      output: ["text"],
    };
    if (m.thinking) {
      const efforts = m.thinking.efforts.filter((e) => e !== "minimal");
      caps.reasoning = { supported: true, ...(efforts.length > 0 ? { effort: efforts } : {}), toggle: true };
    } else if (m.reasoning) {
      caps.reasoning = { supported: true, toggle: false };
    }
    const obj = {
      name: m.name,
      capabilities: caps,
    };
    if (m.reasoning) obj.compatibility = { reasoningField: "reasoning_content" };
    const limit = { context: m.context };
    if (m.maxTokens > 0) {
      limit.input = Math.max(0, m.context - m.maxTokens);
      limit.output = m.maxTokens;
    }
    obj.limit = limit;
    entries.push(obj);
  }
  const body = JSON.stringify(Object.fromEntries(models.map((m, i) => [m.id, entries[i]])), null, 2);
  // Indent the models object body by 6 spaces so its entries sit at 8 spaces.
  return body.split("\n").slice(1, -1).map((line) => "      " + line).join("\n");
}

function updateOpencodeJson(text, models) {
  const providersOpen = findKeyObject(text, "providers", 0);
  if (providersOpen < 0) throw new Error("providers object not found in opencode.json");
  const providersClose = matchingBrace(text, providersOpen);
  const llamaOpen = findKeyObject(text, "llama-cpp", providersOpen, providersClose);
  if (llamaOpen < 0) throw new Error("llama-cpp provider object not found in opencode.json");
  const llamaClose = matchingBrace(text, llamaOpen);
  const modelsOpen = findKeyObject(text, "models", llamaOpen, llamaClose);
  if (modelsOpen < 0) throw new Error("models object not found under llama-cpp in opencode.json");
  const modelsClose = matchingBrace(text, modelsOpen);
  const rendered = renderOpencodeModels(models);
  return text.slice(0, modelsOpen + 1) + "\n" + rendered + "\n      " + text.slice(modelsClose);
}

function sync(label, path, update) {
  const oldText = readFileSync(path, "utf8");
  const newText = update(oldText);
  if (newText === oldText) {
    console.log(`${label}: up to date (${path})`);
    return true;
  }
  if (checkOnly) {
    console.log(`${label}: OUT OF DATE (${path})`);
    return false;
  }
  writeFileSync(path, newText);
  console.log(`${label}: updated (${path})`);
  return true;
}

if (typeof Bun?.YAML?.parse !== "function") {
  console.error("Bun.YAML.parse is required (Bun >= 1.2.8)");
  process.exit(2);
}

const models = loadModels();
if (models.length === 0) {
  console.error("no synced models found in " + paths.source);
  process.exit(2);
}
console.log(`source: ${paths.source} (${models.length} models: ${models.map((m) => m.id).join(", ")})`);
const okOmp = sync("omp models.yml", paths.omp, (text) => updateOmpModelsYml(text, models));
const okOpencode = sync("opencode.json", paths.opencode, (text) => updateOpencodeJson(text, models));
process.exit(okOmp && okOpencode ? 0 : 1);
