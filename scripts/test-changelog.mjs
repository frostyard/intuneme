import assert from "node:assert/strict";
import { after, test } from "node:test";
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { execFileSync, spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { HEADINGS, comparePaths, escapeTerminal, globToRegExp, validateFragment } from "./changelog.mjs";

const repo = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const script = join(repo, "scripts", "changelog.mjs");
const temporary = [];

after(() => {
  for (const directory of temporary) rmSync(directory, { recursive: true, force: true });
});

// Every git below, also the one the scripts under test start, inherits this
// environment. Without it the user's settings apply: commit.gpgsign with no
// signer fails each fixture commit. The two core settings replace the ignore
// and attributes files that git reads from the home directory by default.
const settings = mkdtempSync(join(tmpdir(), "changelog-git-settings-"));
temporary.push(settings);
writeFileSync(join(settings, "config"), "[core]\n\texcludesFile = /dev/null\n\tattributesFile = /dev/null\n");
for (const name of Object.keys(process.env)) {
  if (name.startsWith("GIT_CONFIG")) delete process.env[name];
}
process.env.GIT_CONFIG_GLOBAL = join(settings, "config");
process.env.GIT_CONFIG_NOSYSTEM = "1";

function git(root, ...args) {
  return execFileSync("git", ["-C", root, ...args], {
    encoding: "utf8",
    env: {
      ...process.env,
      GIT_AUTHOR_NAME: "Fixture",
      GIT_AUTHOR_EMAIL: "fixture@example.test",
      GIT_COMMITTER_NAME: "Fixture",
      GIT_COMMITTER_EMAIL: "fixture@example.test",
    },
  });
}

function gitAt(root, date, ...args) {
  return execFileSync("git", ["-C", root, ...args], {
    encoding: "utf8",
    env: {
      ...process.env,
      GIT_AUTHOR_NAME: "Fixture",
      GIT_AUTHOR_EMAIL: "fixture@example.test",
      GIT_AUTHOR_DATE: date,
      GIT_COMMITTER_NAME: "Fixture",
      GIT_COMMITTER_EMAIL: "fixture@example.test",
      GIT_COMMITTER_DATE: date,
    },
  });
}

function write(root, relative, text) {
  const path = join(root, relative);
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, text, "utf8");
  return path;
}

function manifest(streams) {
  return JSON.stringify({ schema_version: 1, streams }, null, 2) + "\n";
}

function stable(overrides = {}) {
  return {
    name: "stable",
    directory: "changelog.d",
    mode: "stable",
    tag_pattern: "^v[0-9]+\\.[0-9]+\\.[0-9]+$",
    scope: ["src/**"],
    ignore: ["**/*_test.go"],
    ...overrides,
  };
}

function newRepo(streams = [stable()]) {
  const root = mkdtempSync(join(tmpdir(), "changelog-fragments-"));
  temporary.push(root);
  git(root, "init", "-q", "-b", "main");
  git(root, "config", "user.name", "Fixture");
  git(root, "config", "user.email", "fixture@example.test");
  write(root, ".github/changelog.json", manifest(streams));
  write(root, "changelog.d/README.md", "# Fragments\n");
  git(root, "add", "-A");
  git(root, "commit", "-q", "-m", "base");
  return { root, base: git(root, "rev-parse", "HEAD").trim() };
}

function commit(root, message, files) {
  for (const [relative, text] of Object.entries(files)) write(root, relative, text);
  git(root, "add", "-A");
  git(root, "commit", "-q", "-m", message);
  return git(root, "rev-parse", "HEAD").trim();
}

function commitAt(root, date, message, files) {
  for (const [relative, text] of Object.entries(files)) write(root, relative, text);
  gitAt(root, date, "add", "-A");
  gitAt(root, date, "commit", "-q", "-m", message);
  return gitAt(root, date, "rev-parse", "HEAD").trim();
}

function fragment(heading = "Changed", bullet = "A user-visible change.") {
  return `### ${heading}\n- ${bullet}\n`;
}

function check(root, base, extra = []) {
  return spawnSync(
    process.execPath,
    [
      script,
      "check",
      "--manifest",
      ".github/changelog.json",
      "--base",
      base,
      "--head",
      "HEAD",
      ...extra,
    ],
    { cwd: root, encoding: "utf8" }
  );
}

function parsedCheck(root, base, extra = []) {
  const completed = check(root, base, ["--json", ...extra]);
  assert.equal(completed.status, 0, completed.stdout + completed.stderr);
  return JSON.parse(completed.stdout);
}

function render(root, base, extra = []) {
  return spawnSync(
    process.execPath,
    [
      script,
      "render",
      "--manifest",
      ".github/changelog.json",
      "--stream",
      "stable",
      "--base",
      base,
      "--end",
      "HEAD",
      "--version",
      "1.1.0",
      "--date",
      "2026-12-01",
      ...extra,
    ],
    { cwd: root, encoding: "utf8" }
  );
}

test("fragment grammar accepts the approved headings and rejects malformed input", () => {
  const valid = validateFragment("ok-12345678.md", fragment());
  assert.deepEqual(valid.diagnostics, []);
  assert.deepEqual(valid.groups, [{ heading: "Changed", bullets: ["A user-visible change."] }]);

  for (const heading of HEADINGS) {
    const result = validateFragment("ok-12345678.md", fragment(heading));
    assert.deepEqual(result.diagnostics, [], heading);
  }

  const cases = [
    ["### Other\n- text\n", "unsupported heading"],
    ["### Added\n### Added\n- text\n", "duplicate heading"],
    ["### Added\n- \n", "empty bullet"],
    ["- text\n### Added\n", "before a heading"],
    ["### Added\n- TODO: write this\n", "placeholder token"],
    ["#### Added\n- text\n", "unsupported heading level"],
    ["### Added\n- text\ncontinuation\n", "unexpected line"],
    ["### Added\n", "has no bullets"],
  ];
  for (const [text, message] of cases) {
    const result = validateFragment("bad-12345678.md", text);
    assert.ok(
      result.diagnostics.some((diagnostic) => diagnostic.message.includes(message)),
      `${JSON.stringify(text)} should report ${message}: ${JSON.stringify(result.diagnostics)}`
    );
  }
});

test("glob matching handles recursive, single-segment and exact patterns", () => {
  assert.equal(globToRegExp("src/**").test("src/a/b.go"), true);
  assert.equal(globToRegExp("src/**").test("src"), false);
  assert.equal(globToRegExp("**/*_test.go").test("updex/a_test.go"), true);
  assert.equal(globToRegExp("**/*_test.go").test("a_test.go"), true);
  assert.equal(globToRegExp("go.mod").test("go.mod"), true);
  assert.equal(globToRegExp("go.mod").test("x/go.mod"), false);
});

test("missing, exempt, unclassified and out-of-scope changes are distinguished", () => {
  const repo1 = newRepo();
  commit(repo1.root, "feat: source change", { "src/a.js": "one\n" });
  const missing = parsedCheck(repo1.root, repo1.base, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(missing.counts.in_scope, 1);
  assert.equal(missing.counts.missing, 1);
  assert.equal(missing.counts.exempt, 0);
  assert.equal(missing.counts.out_of_scope, 0);
  assert.equal(missing.streams[0].presence, "missing");

  const exempt = parsedCheck(repo1.root, repo1.base, [
    "--event",
    "pull_request",
    "--labels-json",
    '["no-changelog"]',
  ]);
  assert.equal(exempt.counts.missing, 0);
  assert.equal(exempt.counts.exempt, 1);

  const local = parsedCheck(repo1.root, repo1.base);
  assert.equal(local.counts.missing, 0);
  assert.equal(local.counts.unclassified, 1);

  const repo2 = newRepo();
  commit(repo2.root, "docs: change docs", { "docs/guide.md": "docs\n" });
  const out = parsedCheck(repo2.root, repo2.base, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(out.counts.in_scope, 0);
  assert.equal(out.counts.missing, 0);
  assert.equal(out.counts.out_of_scope, 1);
});

test("a supplied invalid fragment fails only the strict check", () => {
  const repo1 = newRepo();
  commit(repo1.root, "feat: source and bad note", {
    "src/a.js": "one\n",
    "changelog.d/needs-work-12345678.md": "### Unknown\n- text\n",
  });
  const advisory = check(repo1.root, repo1.base, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(advisory.status, 0, advisory.stdout + advisory.stderr);
  const strict = check(repo1.root, repo1.base, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
    "--strict",
  ]);
  assert.equal(strict.status, 1, strict.stdout + strict.stderr);
  const payload = JSON.parse(
    check(repo1.root, repo1.base, [
      "--event",
      "pull_request",
      "--labels-json",
      "[]",
      "--json",
    ]).stdout
  );
  assert.equal(payload.counts.invalid, 1);
  assert.ok(payload.diagnostics.some((diagnostic) => diagnostic.line === 1));
});

test("the help names the exit codes of an invalid fragment and manifest truly", () => {
  const help = spawnSync(process.execPath, [script, "--help"], { encoding: "utf8" });
  assert.equal(help.status, 0, help.stderr);
  assert.match(help.stdout, /--strict\s+returns 1 for an invalid fragment\./);

  const repo1 = newRepo();
  commit(repo1.root, "docs: break the manifest", { ".github/changelog.json": "{\n" });
  const strict = check(repo1.root, repo1.base, ["--strict"]);
  assert.equal(strict.status, 2, strict.stdout + strict.stderr);
});

test("filename, duplicate id and Git mode are validated", () => {
  const repo1 = newRepo();
  commit(repo1.root, "feat: bad names", {
    "src/a.js": "one\n",
    "changelog.d/Bad Name.md": fragment(),
    "changelog.d/first-12345678.md": fragment(),
    "changelog.d/second-12345678.md": fragment(),
  });
  const payload = parsedCheck(repo1.root, repo1.base, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(payload.counts.invalid, 2);
  assert.ok(payload.diagnostics.some((diagnostic) => diagnostic.message.includes("filename")));
  assert.ok(payload.diagnostics.some((diagnostic) => diagnostic.message.includes("duplicate fragment id")));

  const repo2 = newRepo();
  write(repo2.root, "src/a.js", "one\n");
  symlinkSync("../../README.md", join(repo2.root, "changelog.d/link-22334455.md"));
  git(repo2.root, "add", "-A");
  git(repo2.root, "commit", "-q", "-m", "feat: symlink fragment");
  const linked = parsedCheck(repo2.root, repo2.base, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(linked.counts.invalid, 1);
  assert.ok(
    linked.diagnostics.some((diagnostic) => diagnostic.message.includes("regular non-executable"))
  );
});

test("render orders by first inclusion on main then path and reruns byte for byte", () => {
  const repo1 = newRepo();
  const first = commit(repo1.root, "feat: first fragments", {
    "src/a.js": "one\n",
    "changelog.d/zeta-11111111.md": "### Changed\n- The zeta change.\n",
    "changelog.d/alpha-22222222.md": "### Added\n- The alpha change.\n",
  });
  git(repo1.root, "checkout", "-q", "-b", "side", repo1.base);
  commit(repo1.root, "feat: side fragment", {
    "src/b.js": "two\n",
    "changelog.d/beta-33333333.md": "### Fixed\n- The beta fix.\n",
  });
  git(repo1.root, "checkout", "-q", "main");
  git(repo1.root, "merge", "--no-ff", "-q", "side", "-m", "merge side");
  const head = git(repo1.root, "rev-parse", "HEAD").trim();
  assert.notEqual(first, head);

  const manifestPath = join(repo1.root, "out/manifest.json");
  const notesPath = join(repo1.root, "out/notes.md");
  const firstRun = render(repo1.root, repo1.base, [
    "--output",
    notesPath,
    "--manifest-output",
    manifestPath,
  ]);
  assert.equal(firstRun.status, 0, firstRun.stderr);
  const manifestText = readFileSync(manifestPath, "utf8");
  const notes = readFileSync(notesPath, "utf8");
  assert.deepEqual(JSON.parse(manifestText).consumed, [
    "changelog.d/alpha-22222222.md",
    "changelog.d/zeta-11111111.md",
    "changelog.d/beta-33333333.md",
  ]);
  assert.ok(notes.startsWith("## 1.1.0 — 2026-12-01\n"));
  assert.ok(notes.indexOf("### Added") < notes.indexOf("### Changed"));
  assert.ok(notes.indexOf("### Changed") < notes.indexOf("### Fixed"));
  assert.ok(notes.indexOf("alpha change") < notes.indexOf("zeta change"));
  assert.ok(notes.indexOf("zeta change") < notes.indexOf("beta fix"));

  const secondRun = render(repo1.root, repo1.base, [
    "--output",
    notesPath,
    "--manifest-output",
    manifestPath,
  ]);
  assert.equal(secondRun.status, 0, secondRun.stderr);
  assert.equal(readFileSync(notesPath, "utf8"), notes);
  assert.equal(readFileSync(manifestPath, "utf8"), manifestText);
});

test("an empty range renders an empty file and an empty consumed list", () => {
  const repo1 = newRepo();
  commit(repo1.root, "feat: no note yet", { "src/a.js": "one\n" });
  const head = git(repo1.root, "rev-parse", "HEAD").trim();
  const manifestPath = join(repo1.root, "out/manifest.json");
  const notesPath = join(repo1.root, "out/notes.md");
  const completed = spawnSync(
    process.execPath,
    [
      script,
      "render",
      "--manifest",
      ".github/changelog.json",
      "--stream",
      "stable",
      "--base",
      head,
      "--end",
      head,
      "--version",
      "1.1.0",
      "--date",
      "2026-12-01",
      "--output",
      notesPath,
      "--manifest-output",
      manifestPath,
    ],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(completed.status, 0, completed.stderr);
  assert.equal(readFileSync(notesPath, "utf8"), "");
  assert.deepEqual(JSON.parse(readFileSync(manifestPath, "utf8")).consumed, []);
});

test("distinct streams keep their own fragments and render separately", () => {
  const repo1 = newRepo([
    stable(),
    {
      name: "client",
      directory: "client/changelog.d",
      mode: "client",
      tag_pattern: "^client/v[0-9]+\\.[0-9]+\\.[0-9]+$",
      scope: ["client/src/**", "client/package.json"],
    },
  ]);
  commit(repo1.root, "feat: both streams", {
    "src/a.js": "one\n",
    "client/src/app.js": "two\n",
    "changelog.d/stable-11111111.md": "### Changed\n- Stable change.\n",
    "client/changelog.d/client-22222222.md": "### Changed\n- Client change.\n",
  });
  const payload = parsedCheck(repo1.root, repo1.base, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(payload.counts.missing, 0);
  assert.equal(payload.counts.changed_fragments, 2);
  assert.equal(payload.counts.in_scope, 2);

  const client = spawnSync(
    process.execPath,
    [
      script,
      "render",
      "--manifest",
      ".github/changelog.json",
      "--stream",
      "client",
      "--base",
      repo1.base,
      "--end",
      "HEAD",
      "--version",
      "client/v0.4.0",
      "--date",
      "2026-12-01",
    ],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(client.status, 0, client.stderr);
  assert.match(client.stdout, /## client\/v0\.4\.0 — 2026-12-01/);
  assert.match(client.stdout, /Client change\./);
  assert.doesNotMatch(client.stdout, /Stable change\./);
});

test("an empty manifest reports every change as out of scope", () => {
  const repo1 = newRepo([]);
  commit(repo1.root, "feat: source change", { "src/a.js": "one\n" });
  const payload = parsedCheck(repo1.root, repo1.base, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(payload.counts.missing, 0);
  assert.equal(payload.counts.invalid, 0);
  assert.equal(payload.counts.out_of_scope, 1);
});


test("terminal diagnostics escape control characters and stay one line", () => {
  assert.equal(escapeTerminal("a\\b\t\n\u001b"), "a\\\\b\\t\\n\\x1b");
  const repo1 = newRepo([stable({ name: "stable\u001b\t" })]);
  const badPath = "changelog.d/bad\tname\n-12345678.md";
  commit(repo1.root, "feat: hostile path", { [badPath]: fragment() });
  const completed = check(repo1.root, repo1.base, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(completed.status, 0, completed.stdout + completed.stderr);
  assert.ok(completed.stdout.includes("stable\\x1b\\t"), completed.stdout);
  assert.ok(completed.stdout.includes("bad\\tname\\n-12345678.md"), completed.stdout);
  assert.ok(!completed.stdout.includes("\u001b"), "raw escape character in stdout");
  assert.ok(!completed.stdout.includes("bad\tname"), "raw tab in stdout");
  const payload = JSON.parse(
    check(repo1.root, repo1.base, ["--event", "pull_request", "--labels-json", "[]", "--json"]).stdout
  );
  assert.ok(payload.diagnostics.some((diagnostic) => diagnostic.path === badPath));
  assert.equal(payload.streams[0].name, "stable\u001b\t");
});

test("render diagnostics escape control characters in a path", () => {
  const repo1 = newRepo();
  const badPath = "changelog.d/bad\tname\n-12345678.md";
  commit(repo1.root, "feat: invalid hostile path", {
    [badPath]: "### Unknown\n- text\n",
    "src/a.js": "one\n",
  });
  const completed = render(repo1.root, repo1.base);
  assert.equal(completed.status, 2);
  const lines = completed.stderr.replace(/\n$/, "").split("\n");
  assert.equal(lines.length, 1, completed.stderr);
  assert.ok(lines[0].includes("bad\\tname\\n-12345678.md"), lines[0]);
  assert.ok(!lines[0].includes("bad\tname"), "raw tab in stderr");
  assert.equal(completed.stdout, "");
});

test("a deletion and both sides of a rename count as in scope", () => {
  const removed = newRepo();
  commit(removed.root, "feat: shipped file", { "src/a.js": "one\n" });
  const removalBase = git(removed.root, "rev-parse", "HEAD").trim();
  git(removed.root, "rm", "-q", "src/a.js");
  git(removed.root, "commit", "-q", "-m", "feat: remove shipped file");
  const deletion = parsedCheck(removed.root, removalBase, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(deletion.counts.in_scope, 1);
  assert.equal(deletion.counts.missing, 1);

  const movedOut = newRepo();
  commit(movedOut.root, "feat: shipped file", { "src/a.js": "one\n" });
  const outBase = git(movedOut.root, "rev-parse", "HEAD").trim();
  mkdirSync(join(movedOut.root, "docs"), { recursive: true });
  git(movedOut.root, "mv", "src/a.js", "docs/a.md");
  git(movedOut.root, "commit", "-q", "-m", "docs: move file out of shipped scope");
  const out = parsedCheck(movedOut.root, outBase, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(out.counts.in_scope, 1);
  assert.equal(out.counts.out_of_scope, 1);
  assert.equal(out.counts.missing, 1);

  const movedIn = newRepo();
  commit(movedIn.root, "docs: file outside shipped scope", { "docs/a.md": "one\n" });
  const inBase = git(movedIn.root, "rev-parse", "HEAD").trim();
  mkdirSync(join(movedIn.root, "src"), { recursive: true });
  git(movedIn.root, "mv", "docs/a.md", "src/a.js");
  git(movedIn.root, "commit", "-q", "-m", "feat: move file into shipped scope");
  const into = parsedCheck(movedIn.root, inBase, [
    "--event",
    "pull_request",
    "--labels-json",
    "[]",
  ]);
  assert.equal(into.counts.in_scope, 1);
  assert.equal(into.counts.out_of_scope, 1);
  assert.equal(into.counts.missing, 1);
});

test("path comparison is locale independent", () => {
  assert.equal(comparePaths("Z", "a"), -1);
  assert.equal(comparePaths("a", "Z"), 1);
  assert.equal(comparePaths("a", "a"), 0);
});

function releaseRepo() {
  const repo1 = newRepo();
  mkdirSync(join(repo1.root, "scripts"), { recursive: true });
  copyFileSync(join(repo, "scripts/changelog.mjs"), join(repo1.root, "scripts/changelog.mjs"));
  git(repo1.root, "add", "-A");
  git(repo1.root, "commit", "-q", "-m", "fixture helper");
  return { ...repo1, base: git(repo1.root, "rev-parse", "HEAD").trim() };
}

function pathWithoutNode(root) {
  const bin = join(root, "tools-without-node");
  mkdirSync(bin, { recursive: true });
  for (const tool of ["git", "grep", "mkdir", "date", "sh"]) {
    const path = execFileSync("sh", ["-c", `command -v ${tool}`], { encoding: "utf8" }).trim();
    symlinkSync(path, join(bin, tool));
  }
  return bin;
}

test("release-notes.sh emits an argument only for a populated stable range", () => {
  const repo1 = releaseRepo();
  git(repo1.root, "tag", "v1.0.0");
  commit(repo1.root, "feat: note for stable", {
    "src/a.js": "one\n",
    "changelog.d/release-11111111.md": "### Changed\n- A stable change.\n",
  });
  const sha = git(repo1.root, "rev-parse", "HEAD").trim();
  const scriptPath = join(repo, "scripts", "release-notes.sh");
  const populated = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "v1.1.0", sha, join(repo1.root, "out")],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(populated.status, 0, populated.stderr);
  assert.match(populated.stdout, /^--release-notes=/);
  const curated = populated.stdout.trimEnd();
  assert.equal(`release --clean${curated ? ` ${curated}` : ""}`, `release --clean --release-notes=${join(repo1.root, "out/curated-release-notes.md")}`);

  const empty = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "v1.1.0", repo1.base, join(repo1.root, "empty")],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(empty.status, 0, empty.stderr);
  assert.equal(empty.stdout, "");
  assert.equal(`release --clean${empty.stdout.trimEnd()}`, "release --clean");

  const unsupported = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "dev", sha, join(repo1.root, "dev")],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(unsupported.status, 0, unsupported.stderr);
  assert.equal(unsupported.stdout, "");

  git(repo1.root, "tag", "v1.1.0");
  commit(repo1.root, "fix: no new fragment", { "src/b.js": "two\n" });
  const quiet = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "v1.2.0", "HEAD", join(repo1.root, "quiet")],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(quiet.status, 0, quiet.stderr);
  assert.equal(quiet.stdout, "");
});

test("release-notes.sh keeps generated notes for an invalid fragment", () => {
  const repo1 = releaseRepo();
  git(repo1.root, "tag", "v1.0.0");
  commit(repo1.root, "feat: bad note", {
    "src/a.js": "one\n",
    "changelog.d/bad-11111111.md": "### Unknown\n- text\n",
  });
  const sha = git(repo1.root, "rev-parse", "HEAD").trim();
  const scriptPath = join(repo, "scripts", "release-notes.sh");
  const completed = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "v1.1.0", sha, join(repo1.root, "out")],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(completed.status, 0, completed.stderr);
  assert.equal(completed.stdout, "");
  assert.match(completed.stderr, /generated notes remain/);
});


test("the tool runs from a checkout whose path contains spaces", () => {
  const repo1 = releaseRepo();
  git(repo1.root, "tag", "v1.0.0");
  const target = commit(repo1.root, "feat: note for stable", {
    "src/a.js": "one\n",
    "changelog.d/release-44444444.md": fragment(),
  });
  const parent = mkdtempSync(join(tmpdir(), "changelog-spaces-"));
  temporary.push(parent);
  const spaced = join(parent, "checkout with spaces");
  git(repo1.root, "clone", "-q", repo1.root, spaced);

  const checked = spawnSync(process.execPath, ["scripts/changelog.mjs", "check", "--base", "v1.0.0"], {
    cwd: spaced,
    encoding: "utf8",
  });
  assert.equal(checked.status, 0, checked.stderr);
  assert.match(checked.stdout, /presence=present/);

  const out = join(spaced, "out");
  const selected = spawnSync(
    "sh",
    [join(repo, "scripts", "release-notes.sh"), ".github/changelog.json", "stable", "v1.1.0", target, out],
    { cwd: spaced, encoding: "utf8" }
  );
  assert.equal(selected.status, 0, selected.stderr);
  assert.equal(selected.stdout, `--release-notes=${join(out, "curated-release-notes.md")}\n`);
});

test("release selector skips prereleases and unrelated newer tags", () => {
  const repo1 = releaseRepo();
  git(repo1.root, "tag", "v1.0.0");
  const stableBase = git(repo1.root, "rev-parse", "v1.0.0^{commit}").trim();
  git(repo1.root, "checkout", "-q", "-b", "unrelated");
  commit(repo1.root, "feat: unrelated side work", { "docs/side.md": "side\n" });
  gitAt(repo1.root, "2025-12-31T00:00:00Z", "tag", "-a", "v9.0.0", "-m", "unrelated");
  git(repo1.root, "checkout", "-q", "main");
  commit(repo1.root, "feat: prerelease note", {
    "src/a.js": "one\n",
    "changelog.d/release-11111111.md": "### Changed\n- A stable change.\n",
  });
  gitAt(repo1.root, "2026-01-01T00:00:00Z", "tag", "-a", "v1.1.0-rc1", "-m", "prerelease");
  const target = commitAt(repo1.root, "2026-01-03T00:00:00Z", "feat: stable target", {
    "src/b.js": "two\n",
  });
  gitAt(repo1.root, "2026-01-02T03:04:05Z", "tag", "-a", "v1.1.0", "-m", "release");

  const out = join(repo1.root, "out");
  const scriptPath = join(repo, "scripts", "release-notes.sh");
  const first = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "v1.1.0", target, out],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(first.status, 0, first.stderr);
  assert.match(first.stdout, /^--release-notes=/, first.stderr);
  const manifest = JSON.parse(readFileSync(join(out, "curated-release-notes.json"), "utf8"));
  assert.equal(manifest.base, stableBase);
  const notes = readFileSync(join(out, "curated-release-notes.md"), "utf8");
  assert.match(notes, /^## 1\.1\.0 — 2026-01-02$/m);

  const second = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "v1.1.0", target, out],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(second.status, 0, second.stderr);
  assert.equal(readFileSync(join(out, "curated-release-notes.md"), "utf8"), notes);
});

test("release selector uses the target commit date for a lightweight tag", () => {
  const repo1 = releaseRepo();
  git(repo1.root, "tag", "v1.0.0");
  const target = commitAt(repo1.root, "2026-02-03T04:05:06Z", "feat: lightweight target", {
    "src/a.js": "one\n",
    "changelog.d/release-22222222.md": "### Fixed\n- A stable fix.\n",
  });
  git(repo1.root, "tag", "v1.1.0");
  const out = join(repo1.root, "out");
  const scriptPath = join(repo, "scripts", "release-notes.sh");
  const completed = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "v1.1.0", target, out],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(completed.status, 0, completed.stderr);
  assert.match(readFileSync(join(out, "curated-release-notes.md"), "utf8"), /^## 1\.1\.0 — 2026-02-03$/m);
});

test("release selector falls back without partial args on output or tool errors", () => {
  const repo1 = releaseRepo();
  git(repo1.root, "tag", "v1.0.0");
  const target = commitAt(repo1.root, "2026-03-04T05:06:07Z", "feat: selector target", {
    "src/a.js": "one\n",
    "changelog.d/release-33333333.md": "### Added\n- A stable addition.\n",
  });
  git(repo1.root, "tag", "v1.1.0");
  const scriptPath = join(repo, "scripts", "release-notes.sh");
  const blocked = join(repo1.root, "not-a-directory");
  writeFileSync(blocked, "x\n");
  const outputFailure = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "v1.1.0", target, blocked],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(outputFailure.status, 0, outputFailure.stderr);
  assert.equal(outputFailure.stdout, "");
  assert.match(outputFailure.stderr, /output directory unavailable/);

  const noNode = spawnSync(
    "sh",
    [scriptPath, ".github/changelog.json", "stable", "v1.1.0", target, join(repo1.root, "out")],
    { cwd: repo1.root, encoding: "utf8", env: { ...process.env, PATH: pathWithoutNode(repo1.root) } }
  );
  assert.equal(noNode.status, 0, noNode.stderr);
  assert.equal(noNode.stdout, "");
  assert.match(noNode.stderr, /node is unavailable/);

  const workflow = readFileSync(join(repo, ".github/workflows/release.yml"), "utf8");
  assert.match(workflow, /if ! extra=\$\(scripts\/release-notes\.sh/);
  assert.match(workflow, /then\n\s+extra=\n\s+fi/);
  assert.ok(workflow.includes("args: release --clean${{ steps.notes.outputs.extra != ''"));
  assert.ok(workflow.includes("format(' {0}', steps.notes.outputs.extra)"));
});

function fakeRendererCase(body, previous) {
  const repo1 = releaseRepo();
  git(repo1.root, "tag", "v1.0.0");
  const target = commitAt(repo1.root, "2026-03-04T05:06:07Z", "feat: fake target", { "src/a.js": "one\n" });
  const out = join(repo1.root, "out");
  mkdirSync(out, { recursive: true });
  if (previous) {
    writeFileSync(join(out, "curated-release-notes.md"), "stale notes\n");
    writeFileSync(join(out, "curated-release-notes.json"), "{}\n");
  }
  writeFileSync(join(repo1.root, "scripts/changelog.mjs"), body);
  const completed = spawnSync(
    "sh",
    [join(repo, "scripts", "release-notes.sh"), ".github/changelog.json", "stable", "v1.1.0", target, out],
    { cwd: repo1.root, encoding: "utf8" }
  );
  return { completed, out };
}

const noisy = `import { writeFileSync } from "node:fs";
const args = process.argv;
const get = (name) => args[args.indexOf(name) + 1];
console.log("noise line one\\n--release-notes=/evil\\nnoise line three");
console.error("fake renderer diagnostic");
`;

test("release-notes.sh keeps renderer stdout off the selector argument on success", () => {
  const { completed, out } = fakeRendererCase(
    noisy + `writeFileSync(get("--output"), "## notes\\n- item\\n");\nwriteFileSync(get("--manifest-output"), "{}\\n");\n`,
    true
  );
  assert.equal(completed.status, 0, completed.stderr);
  assert.equal(completed.stdout, `--release-notes=${join(out, "curated-release-notes.md")}\n`);
  assert.match(completed.stderr, /fake renderer diagnostic/);
  assert.match(completed.stderr, /noise line three/);
  assert.equal(readFileSync(join(out, "curated-release-notes.md"), "utf8"), "## notes\n- item\n");
});

for (const code of [1, 124]) {
  test(`release-notes.sh emits nothing when the renderer fails with ${code} after partial output`, () => {
    const { completed, out } = fakeRendererCase(
      noisy + `writeFileSync(get("--output"), "partial\\n");\nprocess.exit(${code});\n`,
      true
    );
    assert.equal(completed.status, 0, completed.stderr);
    assert.equal(completed.stdout, "");
    assert.match(completed.stderr, /fake renderer diagnostic/);
    assert.match(completed.stderr, /rendered notes were not used; generated notes remain/);
    assert.equal(existsSync(join(out, "curated-release-notes.md")), false);
    assert.equal(existsSync(join(out, "curated-release-notes.json")), false);
  });
}

test("release-notes.sh does not trust a stale file when the renderer succeeds without output", () => {
  const { completed } = fakeRendererCase(noisy, true);
  assert.equal(completed.status, 0, completed.stderr);
  assert.equal(completed.stdout, "");
});

test("release-notes.sh keeps the exit-0 fallback when old output cannot be cleared", () => {
  const repo1 = releaseRepo();
  git(repo1.root, "tag", "v1.0.0");
  const target = commitAt(repo1.root, "2026-03-04T05:06:07Z", "feat: fake target", { "src/a.js": "one\n" });
  const out = join(repo1.root, "out");
  mkdirSync(join(out, "curated-release-notes.json"), { recursive: true });
  const completed = spawnSync(
    "sh",
    [join(repo, "scripts", "release-notes.sh"), ".github/changelog.json", "stable", "v1.1.0", target, out],
    { cwd: repo1.root, encoding: "utf8" }
  );
  assert.equal(completed.status, 0, completed.stderr);
  assert.equal(completed.stdout, "");
  assert.match(completed.stderr, /generated notes remain/);
});

test("advisory workflow limits label events and keeps meaningful checks", () => {
  const workflow = readFileSync(join(repo, ".github/workflows/changelog.yml"), "utf8");
  assert.match(workflow, /types: \[opened, synchronize, reopened, labeled, unlabeled\]/);
  assert.match(workflow, /merge_group:\s*\n\s*types: \[checks_requested\]/);
  assert.match(workflow, /github\.event\.action == 'opened'/);
  assert.match(workflow, /github\.event\.label\.name == 'no-changelog'/);
  assert.match(workflow, /group: changelog-.*github\.event\.action/);
  assert.match(workflow, /Run strict changelog fixtures \(advisory, non-blocking\)/);
  assert.match(workflow, /scripts\/test-changelog-ci\.sh/);
  const makefile = readFileSync(join(repo, "Makefile"), "utf8");
  assert.match(makefile, /^test-changelog:\n\tnode --test scripts\/test-changelog\.mjs$/m);
});

test("advisory workflow forwards the pull request's labels to the check", () => {
  const repo1 = releaseRepo();
  const head = commit(repo1.root, "feat: no fragment", { "src/a.js": "one\n" });
  const workflow = readFileSync(join(repo, ".github/workflows/changelog.yml"), "utf8");
  const step = workflow.slice(workflow.indexOf("- name: Check changelog fragments"));
  const command = step.slice(step.indexOf("run: |\n") + "run: |\n".length);

  for (const [labels, presence] of [
    [[], "missing"],
    [["bug", "no-changelog"], "exempt"],
  ]) {
    // What each expression in the step's env holds for this pull request.
    const context = {
      "github.event.pull_request.base.sha || github.event.merge_group.base_sha": repo1.base,
      "github.event.pull_request.head.sha || github.event.merge_group.head_sha": head,
      "toJSON(github.event.pull_request.labels.*.name)": JSON.stringify(labels, null, 2),
      "github.event_name": "pull_request",
    };
    const env = { ...process.env };
    for (const [, name, expression] of step.matchAll(/^ {10}([A-Z]+): \$\{\{ (.+) \}\}$/gm)) {
      assert.ok(expression in context, `${name} has an unexpected value: ${expression}`);
      env[name] = context[expression];
    }
    const completed = spawnSync("bash", ["-e", "-c", command], { cwd: repo1.root, encoding: "utf8", env });
    assert.equal(completed.status, 0, completed.stdout + completed.stderr);
    assert.match(completed.stdout, new RegExp(`presence=${presence} `), completed.stderr);
  }
});

test("hosted fixture wrapper reports a forced failure without failing", () => {
  const directory = mkdtempSync(join(tmpdir(), "changelog-forced-failure-"));
  temporary.push(directory);
  const forced = join(directory, "forced.test.mjs");
  writeFileSync(
    forced,
    'import assert from "node:assert/strict";\nimport { test } from "node:test";\ntest("forced", () => assert.fail("harmless forced fixture failure"));\n'
  );
  const log = join(directory, "fixtures.log");
  const summary = join(directory, "summary.md");
  const environment = { ...process.env, GITHUB_STEP_SUMMARY: summary };
  delete environment.NODE_TEST_CONTEXT;
  const completed = spawnSync(
    "sh",
    [join(repo, "scripts", "test-changelog-ci.sh"), forced, log],
    { cwd: repo, encoding: "utf8", env: environment }
  );
  assert.equal(completed.status, 0, completed.stderr);
  assert.match(completed.stdout, /harmless forced fixture failure/);
  assert.match(completed.stdout, /::warning::Changelog fixture suite failed/);
  assert.match(readFileSync(summary, "utf8"), /Changelog fixture suite failed \(advisory only\)/);
});
