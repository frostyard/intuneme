#!/usr/bin/env node
// Changelog fragment checker and renderer (opt-in pilot).
//
// Read-only by default. The checker reads a small manifest, the changed paths
// between a base and a head commit, and the fragment files in the head tree.
// The renderer takes a stream, a base, an end, a version and a caller-supplied
// date, and returns deterministic Markdown plus the ordered consumed paths.
//
// No network, no credentials, and no writes unless --output or
// --manifest-output is given.

import { execFileSync } from "node:child_process";
import { readFileSync, writeFileSync, mkdirSync } from "node:fs";
import { basename, dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";

export const HEADINGS = ["Added", "Changed", "Deprecated", "Removed", "Fixed", "Security"];
const FRAGMENT_NAME = /^[a-z0-9]+(?:-[a-z0-9]+)*-[0-9a-f]{8}\.md$/;
const PLACEHOLDER = /\b(?:TODO|TBD|FIXME|XXX)\b/i;
const RESERVED = new Set(["README.md"]);
const USAGE = `Usage:
  node scripts/changelog.mjs check --manifest PATH --base REF [--head REF] [--event EVENT] [--labels-json JSON] [--strict] [--advisory] [--json]
  node scripts/changelog.mjs render --manifest PATH --stream NAME --base REF --end REF --version VERSION --date YYYY-MM-DD [--output PATH] [--manifest-output PATH]

check is advisory: missing/exempt/out-of-scope findings never fail it. --strict
returns 1 for an invalid fragment. render returns 2 for malformed
input and writes nothing then.`;

class ChangelogError extends Error {}

function fail(message) {
  throw new ChangelogError(message);
}

// Terminal diagnostics are single inert lines. Escape backslashes, control
// characters and Unicode line separators; JSON mode keeps its own escaping.
export function escapeTerminal(value) {
  return String(value)
    .replace(/\\/g, "\\\\")
    .replace(/[\u0000-\u001f\u007f-\u009f\u2028\u2029]/g, (character) => {
      const code = character.codePointAt(0);
      if (code === 0x0a) return "\\n";
      if (code === 0x0d) return "\\r";
      if (code === 0x09) return "\\t";
      return `\\x${code.toString(16).padStart(2, "0")}`;
    });
}

export function comparePaths(left, right) {
  return left < right ? -1 : left > right ? 1 : 0;
}

function git(root, args) {
  try {
    return execFileSync("git", args, {
      cwd: root,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
      maxBuffer: 32 * 1024 * 1024,
    });
  } catch (error) {
    const stderr = String(error.stderr || "").trim().split("\n").slice(-3).join(" ");
    fail(`git ${args[0]} failed${stderr ? `: ${stderr}` : ""}`);
  }
}

function resolveCommit(root, ref) {
  if (!ref) fail("a commit ref is required");
  try {
    const commit = execFileSync("git", ["rev-parse", "--verify", `${ref}^{commit}`], {
      cwd: root,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    }).trim();
    if (commit) return commit;
  } catch {
    // Fall through to the shared error below.
  }
  fail(`cannot resolve ${JSON.stringify(ref)} to a commit`);
}

function isAncestor(root, ancestor, descendant) {
  try {
    execFileSync("git", ["merge-base", "--is-ancestor", ancestor, descendant], {
      cwd: root,
      stdio: "ignore",
    });
    return true;
  } catch {
    return false;
  }
}

function changedPaths(root, base, head) {
  const output = git(root, [
    "diff",
    "--name-status",
    "-z",
    "--find-renames",
    `${base}...${head}`,
  ]);
  const tokens = output.split("\0").filter(Boolean);
  const records = [];
  for (let index = 0; index < tokens.length; index++) {
    const status = tokens[index];
    if (status.startsWith("R") || status.startsWith("C")) {
      const from = tokens[++index];
      const path = tokens[++index];
      records.push({ status, path, from });
    } else {
      records.push({ status, path: tokens[++index], from: null });
    }
  }
  return records;
}

function flattenChanged(records) {
  const paths = [];
  for (const record of records) {
    if (record.from) paths.push(record.from);
    paths.push(record.path);
  }
  return paths;
}

function treeEntries(root, commit, directory) {
  let output;
  try {
    output = execFileSync(
      "git",
      ["ls-tree", "-r", "-z", commit, "--", directory],
      { cwd: root, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] },
    );
  } catch (error) {
    const stderr = String(error.stderr || "").trim();
    fail(`git ls-tree failed${stderr ? `: ${stderr}` : ""}`);
  }
  const entries = [];
  for (const record of output.split("\0")) {
    if (!record) continue;
    const tab = record.indexOf("\t");
    if (tab < 0) continue;
    const meta = record.slice(0, tab).split(" ");
    const path = record.slice(tab + 1);
    entries.push({ mode: meta[0], type: meta[1], path });
  }
  return entries;
}

function readAt(root, commit, path) {
  return git(root, ["show", `${commit}:${path}`]);
}

function existsAt(root, commit, path) {
  try {
    execFileSync("git", ["cat-file", "-e", `${commit}:${path}`], {
      cwd: root,
      stdio: "ignore",
    });
    return true;
  } catch {
    return false;
  }
}

function firstParentCommits(root, base, end) {
  const output = git(root, ["rev-list", "--first-parent", "--reverse", `${base}..${end}`]);
  return output.split("\n").filter(Boolean);
}

export function globToRegExp(glob) {
  let source = "^";
  for (let index = 0; index < glob.length; index++) {
    const character = glob[index];
    if (character === "*") {
      if (glob[index + 1] === "*") {
        if (glob[index + 2] === "/") {
          source += "(?:.*/)?";
          index += 2;
        } else {
          source += ".*";
          index += 1;
        }
      } else {
        source += "[^/]*";
      }
    } else if (character === "?") {
      source += "[^/]";
    } else if ("\\^$+?.()|{}[]".includes(character)) {
      source += `\\${character}`;
    } else {
      source += character;
    }
  }
  return new RegExp(`${source}$`);
}

function pathMatches(path, patterns) {
  return (patterns || []).some((pattern) => globToRegExp(pattern).test(path));
}

function pathInStream(stream, path) {
  if (pathMatches(path, stream.ignore)) return false;
  return pathMatches(path, stream.scope);
}

function normalizeDirectory(value, where) {
  if (typeof value !== "string" || !value.trim()) {
    fail(`${where}: directory must be a non-empty string`);
  }
  const directory = value.replace(/^\.\//, "").replace(/\/+$/, "");
  if (directory.startsWith("/") || directory.split("/").includes("..") || !directory) {
    fail(`${where}: directory must be a relative path without ".."`);
  }
  return directory;
}

export function loadManifest(path) {
  let parsed;
  try {
    parsed = JSON.parse(readFileSync(path, "utf8"));
  } catch (error) {
    fail(`cannot read manifest ${path}: ${error.message}`);
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    fail("manifest must be a JSON object");
  }
  if (parsed.schema_version !== 1) {
    fail("manifest schema_version must be 1");
  }
  if (!Array.isArray(parsed.streams)) {
    fail("manifest streams must be an array");
  }
  const names = new Set();
  const streams = parsed.streams.map((stream, index) => {
    const where = `manifest stream ${index + 1}`;
    if (!stream || typeof stream !== "object" || Array.isArray(stream)) {
      fail(`${where} must be an object`);
    }
    if (typeof stream.name !== "string" || !stream.name.trim()) {
      fail(`${where}: name must be a non-empty string`);
    }
    if (names.has(stream.name)) fail(`${where}: duplicate stream name ${stream.name}`);
    names.add(stream.name);
    if (!Array.isArray(stream.scope) || stream.scope.length === 0) {
      fail(`${where}: scope must be a non-empty array of path patterns`);
    }
    for (const pattern of stream.scope) {
      if (typeof pattern !== "string" || !pattern) fail(`${where}: scope patterns must be non-empty strings`);
    }
    const ignore = stream.ignore === undefined ? [] : stream.ignore;
    if (!Array.isArray(ignore)) fail(`${where}: ignore must be an array when present`);
    for (const pattern of ignore) {
      if (typeof pattern !== "string" || !pattern) fail(`${where}: ignore patterns must be non-empty strings`);
    }
    return {
      name: stream.name,
      directory: normalizeDirectory(stream.directory, where),
      mode: typeof stream.mode === "string" ? stream.mode : "stable",
      tag_pattern: typeof stream.tag_pattern === "string" ? stream.tag_pattern : "",
      scope: stream.scope,
      ignore,
    };
  });
  return { schema_version: 1, streams };
}

export function validateFragment(path, text) {
  const diagnostics = [];
  const lines = text.split(/\r?\n/);
  const groups = new Map();
  const seen = new Set();
  let current = null;

  for (let index = 0; index < lines.length; index++) {
    const line = lines[index];
    const lineNumber = index + 1;
    if (!line.trim()) continue;
    if (PLACEHOLDER.test(line)) {
      diagnostics.push({ path, line: lineNumber, message: "placeholder token is not allowed" });
    }
    const heading = line.match(/^###\s+(.+?)\s*$/);
    if (heading) {
      const name = heading[1];
      if (!HEADINGS.includes(name)) {
        diagnostics.push({ path, line: lineNumber, message: `unsupported heading ${JSON.stringify(name)}` });
      } else if (seen.has(name)) {
        diagnostics.push({ path, line: lineNumber, message: `duplicate heading ${JSON.stringify(name)}` });
      } else {
        seen.add(name);
        current = name;
        groups.set(name, []);
      }
      continue;
    }
    if (/^#{1,6}\s+/.test(line.trim())) {
      diagnostics.push({ path, line: lineNumber, message: "unsupported heading level; use ### heading" });
      continue;
    }
    if (/^-\s+/.test(line)) {
      const bullet = line.replace(/^-\s+/, "").trim();
      if (!current) {
        diagnostics.push({ path, line: lineNumber, message: "bullet appears before a heading" });
      } else if (!bullet) {
        diagnostics.push({ path, line: lineNumber, message: "empty bullet" });
      } else {
        groups.get(current).push(bullet);
      }
      continue;
    }
    diagnostics.push({ path, line: lineNumber, message: "unexpected line; use a heading or a single-line - bullet" });
  }

  if (groups.size === 0) {
    diagnostics.push({ path, line: 1, message: "at least one approved heading is required" });
  }
  for (const [name, bullets] of groups) {
    if (bullets.length === 0) {
      diagnostics.push({ path, line: 1, message: `heading ${JSON.stringify(name)} has no bullets` });
    }
  }
  return {
    groups: [...groups.entries()].map(([heading, bullets]) => ({ heading, bullets })),
    diagnostics,
  };
}

function fragmentEntries(root, commit, stream) {
  return treeEntries(root, commit, stream.directory)
    .filter((entry) => entry.path.startsWith(`${stream.directory}/`))
    .filter((entry) => entry.path.endsWith(".md") && !RESERVED.has(basename(entry.path)))
    .sort((a, b) => comparePaths(a.path, b.path));
}

function anyFragmentPath(streams, path) {
  return streams.some((stream) => path.startsWith(`${stream.directory}/`));
}

function parseLabels(values) {
  if (values["labels-json"] !== undefined) {
    const raw = values["labels-json"];
    if (raw === "" || raw === "null") return null;
    let parsed;
    try {
      parsed = JSON.parse(raw);
    } catch {
      fail("--labels-json must be a JSON array of label names");
    }
    if (!Array.isArray(parsed) || parsed.some((label) => typeof label !== "string")) {
      fail("--labels-json must be a JSON array of label names");
    }
    return parsed;
  }
  if (values.labels !== undefined) {
    if (values.labels === "") return [];
    return values.labels.split(",").map((label) => label.trim()).filter(Boolean);
  }
  return null;
}

export function checkFragments({ root, manifest, base, head, labels, event }) {
  const streams = manifest.streams;
  const changedRecords = changedPaths(root, base, head);
  const changed = flattenChanged(changedRecords);
  const changedSet = new Set(changed);
  const diagnostics = [];
  const streamResults = [];
  const invalidPaths = new Set();
  const counts = {
    changed: changed.length,
    in_scope: 0,
    missing: 0,
    invalid: 0,
    exempt: 0,
    out_of_scope: 0,
    unclassified: 0,
    fragments: 0,
    changed_fragments: 0,
  };
  const labelsKnown = labels !== null;
  const labelSet = new Set(labels || []);

  for (const stream of streams) {
    const entries = fragmentEntries(root, head, stream);
    counts.fragments += entries.length;
    const ids = new Map();
    const streamDiagnostics = [];

    for (const entry of entries) {
      if (FRAGMENT_NAME.test(basename(entry.path)) === false) {
        const diagnostic = { stream: stream.name, path: entry.path, line: 1, message: "fragment filename must be <topic>-<8-hex>.md" };
        streamDiagnostics.push(diagnostic);
        invalidPaths.add(entry.path);
        continue;
      }
      const suffix = basename(entry.path).match(/-([0-9a-f]{8})\.md$/)[1];
      if (ids.has(suffix)) {
        streamDiagnostics.push({
          stream: stream.name,
          path: entry.path,
          line: 1,
          message: `duplicate fragment id ${suffix}; already used by ${ids.get(suffix)}`,
        });
        invalidPaths.add(entry.path);
      } else {
        ids.set(suffix, entry.path);
      }
      if (entry.type !== "blob" || entry.mode !== "100644") {
        streamDiagnostics.push({
          stream: stream.name,
          path: entry.path,
          line: 1,
          message: `fragment must be a regular non-executable file (mode ${entry.mode})`,
        });
        invalidPaths.add(entry.path);
        continue;
      }
      const text = readAt(root, head, entry.path);
      const result = validateFragment(entry.path, text);
      for (const diagnostic of result.diagnostics) {
        streamDiagnostics.push({ stream: stream.name, ...diagnostic });
        invalidPaths.add(entry.path);
      }
    }

    const changedFragments = entries.filter((entry) => changedSet.has(entry.path));
    counts.changed_fragments += changedFragments.length;
    const inScope = changed.filter((path) => pathInStream(stream, path));
    counts.in_scope += inScope.length;

    let presence = "none";
    if (inScope.length > 0) {
      if (changedFragments.length > 0) {
        presence = "present";
      } else if (labelSet.has("no-changelog")) {
        presence = "exempt";
        counts.exempt += 1;
      } else if (event === "pull_request" && labelsKnown) {
        presence = "missing";
        counts.missing += 1;
        streamDiagnostics.push({
          stream: stream.name,
          path: "",
          line: 0,
          message: "in-scope change has no changelog fragment and no no-changelog label",
        });
      } else {
        presence = "unclassified";
        counts.unclassified += 1;
      }
    }

    streamResults.push({
      name: stream.name,
      directory: stream.directory,
      in_scope: inScope,
      changed_fragments: changedFragments.map((entry) => entry.path),
      fragments: entries.map((entry) => entry.path),
      presence,
    });
    diagnostics.push(...streamDiagnostics);
  }

  counts.out_of_scope = changed.filter(
    (path) => !anyFragmentPath(streams, path) && !streams.some((stream) => pathInStream(stream, path))
  ).length;
  // The per-stream loop above counted invalid entries once per stream; keep
  // the total at the number of distinct invalid paths.
  counts.invalid = invalidPaths.size;

  return { changed, diagnostics, streams: streamResults, counts };
}

function renderMarkdown(streamFragments, version, date) {
  const lines = [];
  for (const heading of HEADINGS) {
    const bullets = [];
    for (const fragment of streamFragments) {
      for (const group of fragment.groups) {
        if (group.heading === heading) bullets.push(...group.bullets);
      }
    }
    if (bullets.length === 0) continue;
    lines.push(`### ${heading}`);
    for (const bullet of bullets) lines.push(`- ${bullet}`);
    lines.push("");
  }
  if (lines.length === 0) return "";
  lines.unshift(`## ${version} — ${date}`, "");
  return `${lines.join("\n").replace(/\n+$/, "")}\n`;
}

export function renderFragments({ root, manifest, streamName, base, end, version, date }) {
  const stream = manifest.streams.find((candidate) => candidate.name === streamName);
  if (!stream) fail(`stream ${JSON.stringify(streamName)} is not in the manifest`);
  if (!version) fail("--version is required");
  if (!/^\d{4}-\d{2}-\d{2}$/.test(date || "")) fail("--date must be YYYY-MM-DD");
  if (!isAncestor(root, base, end)) fail("base must be an ancestor of end");

  const entries = fragmentEntries(root, end, stream);
  const diagnostics = [];
  const invalidPaths = new Set();
  const fragments = new Map();
  const ids = new Map();
  for (const entry of entries) {
    if (FRAGMENT_NAME.test(basename(entry.path)) === false) {
      diagnostics.push({ path: entry.path, line: 1, message: "fragment filename must be <topic>-<8-hex>.md" });
      invalidPaths.add(entry.path);
      continue;
    }
    const suffix = basename(entry.path).match(/-([0-9a-f]{8})\.md$/)[1];
    if (ids.has(suffix)) {
      diagnostics.push({ path: entry.path, line: 1, message: `duplicate fragment id ${suffix}; already used by ${ids.get(suffix)}` });
      invalidPaths.add(entry.path);
    } else {
      ids.set(suffix, entry.path);
    }
    if (entry.type !== "blob" || entry.mode !== "100644") {
      diagnostics.push({ path: entry.path, line: 1, message: `fragment must be a regular non-executable file (mode ${entry.mode})` });
      invalidPaths.add(entry.path);
      continue;
    }
    const result = validateFragment(entry.path, readAt(root, end, entry.path));
    diagnostics.push(...result.diagnostics);
    if (result.diagnostics.length) invalidPaths.add(entry.path);
    fragments.set(entry.path, result.groups);
  }
  if (diagnostics.length) {
    return { diagnostics, invalid: invalidPaths.size, markdown: "", consumed: [] };
  }

  const commits = firstParentCommits(root, base, end);
  const commitIndex = new Map(commits.map((commit, index) => [commit, index]));
  const consumed = entries
    .filter((entry) => !existsAt(root, base, entry.path))
    .map((entry) => {
      let first = commits.length;
      for (const commit of commits) {
        if (existsAt(root, commit, entry.path)) {
          first = commitIndex.get(commit);
          break;
        }
      }
      return { path: entry.path, first };
    })
    .sort((a, b) => a.first - b.first || comparePaths(a.path, b.path));

  const orderedGroups = consumed.map((entry) => ({ path: entry.path, groups: fragments.get(entry.path) }));
  return {
    diagnostics: [],
    invalid: 0,
    markdown: renderMarkdown(orderedGroups, version, date),
    consumed: consumed.map((entry) => entry.path),
  };
}

function short(commit) {
  return commit.slice(0, 12);
}

function runCheck(values) {
  const root = process.cwd();
  const manifest = loadManifest(resolve(root, values.manifest));
  const base = resolveCommit(root, values.base);
  const head = resolveCommit(root, values.head);
  const event = values.event || "local";
  if (!["local", "pull_request", "merge_group"].includes(event)) {
    fail("--event must be local, pull_request or merge_group");
  }
  const labels = parseLabels(values);
  const result = checkFragments({ root, manifest, base, head, labels, event });
  const output = {
    event,
    base,
    head,
    labels,
    counts: result.counts,
    streams: result.streams,
    diagnostics: result.diagnostics,
  };
  if (values.json) {
    process.stdout.write(`${JSON.stringify(output, null, 2)}\n`);
  } else {
    process.stdout.write(`Changelog check (${escapeTerminal(event)}; ${short(base)}..${short(head)})\n`);
    process.stdout.write(
      `changed=${result.counts.changed} in_scope=${result.counts.in_scope} ` +
        `fragments=${result.counts.fragments} changed_fragments=${result.counts.changed_fragments} ` +
        `missing=${result.counts.missing} invalid=${result.counts.invalid} ` +
        `exempt=${result.counts.exempt} out_of_scope=${result.counts.out_of_scope} ` +
        `unclassified=${result.counts.unclassified}\n`
    );
    for (const stream of result.streams) {
      process.stdout.write(
        `  ${escapeTerminal(stream.name)}: ${escapeTerminal(stream.directory)} presence=${escapeTerminal(stream.presence)} ` +
          `in_scope=${stream.in_scope.length} fragments=${stream.fragments.length}\n`
      );
    }
    for (const diagnostic of result.diagnostics) {
      const location = diagnostic.path
        ? `${diagnostic.path}${diagnostic.line ? `:${diagnostic.line}` : ""}`
        : `stream ${diagnostic.stream}`;
      process.stdout.write(`  ${escapeTerminal(location)}: ${escapeTerminal(diagnostic.message)}\n`);
    }
  }
  return values.strict && result.counts.invalid > 0 ? 1 : 0;
}

function runRender(values) {
  const root = process.cwd();
  const manifest = loadManifest(resolve(root, values.manifest));
  const base = resolveCommit(root, values.base);
  const end = resolveCommit(root, values.end);
  const result = renderFragments({
    root,
    manifest,
    streamName: values.stream,
    base,
    end,
    version: values.version,
    date: values.date,
  });
  if (result.diagnostics.length) {
    for (const diagnostic of result.diagnostics) {
      process.stderr.write(
        `${escapeTerminal(diagnostic.path)}${diagnostic.line ? `:${diagnostic.line}` : ""}: ${escapeTerminal(diagnostic.message)}\n`
      );
    }
    return 2;
  }
  if (values["manifest-output"]) {
    const manifestPath = resolve(root, values["manifest-output"]);
    mkdirSync(dirname(manifestPath), { recursive: true });
    writeFileSync(
      manifestPath,
      `${JSON.stringify(
        {
          stream: values.stream,
          base,
          end,
          version: values.version,
          date: values.date,
          consumed: result.consumed,
        },
        null,
        2
      )}\n`
    );
  }
  if (values.output) {
    const outputPath = resolve(root, values.output);
    mkdirSync(dirname(outputPath), { recursive: true });
    writeFileSync(outputPath, result.markdown);
  } else {
    process.stdout.write(result.markdown);
  }
  return 0;
}

function main(argv) {
  let values;
  let positionals;
  try {
    ({ values, positionals } = parseArgs({
      args: argv,
      allowPositionals: true,
      options: {
        manifest: { type: "string", default: ".github/changelog.json" },
        base: { type: "string" },
        head: { type: "string", default: "HEAD" },
        end: { type: "string", default: "HEAD" },
        stream: { type: "string" },
        version: { type: "string" },
        date: { type: "string" },
        output: { type: "string" },
        "manifest-output": { type: "string" },
        event: { type: "string", default: "local" },
        labels: { type: "string" },
        "labels-json": { type: "string" },
        strict: { type: "boolean", default: false },
        advisory: { type: "boolean", default: false },
        json: { type: "boolean", default: false },
        help: { type: "boolean", default: false },
      },
    }));
  } catch (error) {
    process.stderr.write(`${escapeTerminal(error.message)}\n${USAGE}\n`);
    return 2;
  }

  if (values.help || positionals.length === 0) {
    process.stdout.write(`${USAGE}\n`);
    return values.help ? 0 : 2;
  }
  const command = positionals[0];
  try {
    if (command === "check") return runCheck(values);
    if (command === "render") return runRender(values);
    fail(`unknown command ${JSON.stringify(command)}`);
  } catch (error) {
    if (error instanceof ChangelogError) {
      process.stderr.write(`changelog: ${escapeTerminal(error.message)}\n`);
      return values.advisory ? 0 : 2;
    }
    process.stderr.write(`changelog: ${escapeTerminal(error?.stack || error)}\n`);
    return values.advisory ? 0 : 2;
  }
  return 2;
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  process.exitCode = main(process.argv.slice(2));
}
