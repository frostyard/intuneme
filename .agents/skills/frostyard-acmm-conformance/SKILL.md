---
name: frostyard-acmm-conformance
description: Bring a frostyard repo to Hive ACMM conformance the way core and repogen did — one canonical file per criterion, committed relative symlinks at the ACMM-checked paths, real git trees for directory criteria, a separate public contributor guide on adoption, and new artifacts only where nothing canonical exists. Record the mapping in a repo-local ADR and verify it with the docs-integrity gate and a path-mode check. Use whenever a repo has open Hive ACMM evaluation issues (label `acmm`, "Opened by Hive ACMM Evaluation"), is flagged at ACMM L0/L2/L3, or is asked to satisfy agentic-fleet-management prerequisites.
---

# frostyard-acmm-conformance — satisfy ACMM criteria without duplicating content

The Hive ACMM evaluation grades repositories by checking that fixed paths
exist. Each generated issue lists acceptable paths and states "the content
can follow your project's conventions" — satisfying **any one** listed path
satisfies the criterion, and only existence is checked. The frostyard
answer ([core ADR-0029](https://github.com/frostyard/core/blob/main/docs/adr/0029-acmm-conformance-via-canonical-aliases.md))
is: never create a second copy of anything. A contributor guide serves a
different audience from the agent manual
([core ADR-0097](https://github.com/frostyard/core/blob/main/docs/adr/0097-give-contributors-their-own-guide.md)).
Done looks like: every applicable `acmm` issue closable by one PR,
`scripts/check-docs.mjs` green, zero duplicated content, and the alias table
registered in a repo-local ADR.

Precedents: core's conformance (core ADR-0029 as amended by ADR-0097,
core#22–#40) and repogen's ([repogen ADR-0012](https://github.com/frostyard/repogen/blob/main/docs/adr/0012-acmm-conformance-via-canonical-aliases.md),
repogen#37–#55).

## Steps

1. **Inventory the issues.** `gh issue list --repo frostyard/<repo>
   --label acmm --state open --json number,title,body`. Build a table:
   issue → criterion ID (`acmm:*`) → accepted paths. Set aside anything in
   the range that is *not* a file-existence criterion (substantive
   engineering issues, `hold` labels, already-merged PRs) — those are
   separate work items; never close them from the conformance PR.

2. **Classify each criterion** with these questions, in order:
   - Is the criterion `contrib-guide`? → Apply step 3; do not create a
     new instruction alias for the guide.
   - Does canonical content already exist? → **relative symlink** to it.
   - Is the accepted path a directory? → **real git tree** (an evaluator
     reading the tree API sees a symlink as a blob, not a tree; put a
     `README.md` inside so the tree exists, and symlink any payload
     *inside* it if the payload lives elsewhere).
   - Nothing canonical? → **new artifact that does real work** — never a
     content-free stub.

3. **Unify the agent instruction surface first** (usually criteria
   `agents-md`, `cursor-rules`, `simple-skills`). Merge existing tool
   instruction files (`CLAUDE.md`, `.github/copilot-instructions.md`, …)
   into one canonical `AGENTS.md` — keep all content, deduplicate overlap,
   keep it tool-agnostic — then replace the old files with symlinks:
   `CLAUDE.md`, `GEMINI.md`, `.cursorrules` → `AGENTS.md`;
   `.github/copilot-instructions.md` → `../AGENTS.md`; `.claude/skills` →
   `../.agents/skills`. Targets are always relative, computed from
   the alias's own directory. `AGENTS.md` opens with a header naming its
   alias set and points to the registering ADR. Edit canonical targets,
   not retained aliases.

   **Keep the `contrib-guide` separate.** In new conformance work use a
   regular root `CONTRIBUTING.md`, discoverable from `README.md` and
   `AGENTS.md`. Link the
   [public working agreement](https://github.com/frostyard/core/blob/main/CONTRIBUTING.md)
   for common principles and keep repository-specific contribution steps
   in the repository. Keep an existing regular guide; do not collapse it
   into the agent manual. In an existing repository with a legacy
   `CONTRIBUTING.md` alias, preserve it until that repository deliberately
   adopts the split. In that adoption PR, amend the local alias inventory,
   unlink the alias itself before writing the new regular file, and
   leave `AGENTS.md` and the other alias targets intact. A skill sync is
   not adoption.

4. **Apply the standard mapping** for the rest (adapt paths to what the
   issue accepts):

   | Criterion | Solution |
   | --- | --- |
   | E2E tests | Real tree (`test/e2e/` or `tests/e2e/`) whose README names the repo's actual e2e suite and how to run it; symlink the payload inside if it lives elsewhere |
   | PR template | `.github/pull_request_template.md` mirroring the repo's real gates + docs housekeeping + "aliases untouched" row |
   | Issue templates | `.github/ISSUE_TEMPLATE/` with `config.yml` (`blank_issues_enabled: true` — evaluators file free-form issues) + repo-appropriate templates |
   | Code style config | The config the repo's linter actually runs: `.golangci.yml` (Go, v2 schema), `.prettierrc.json` (docs/JS), etc. — pin what `make lint` does so local and CI agree |
   | Coverage gate | `.coverage-thresholds.json` (schema_version, the three docs-gate rates at 1.0, `never_relax: true`) consumed by `scripts/check-docs.mjs` |
   | Prompts catalog | `.github/prompts/README.md` + `review.prompt.md` runbook naming the repo's real gate commands |
   | EditorConfig | `.editorconfig` for the repo's languages |
   | Correction capture | `.memory/README.md` + `.memory/corrections/` with an empty `.gitkeep` (1 file for each record, five-field schema from core ADR-0018, form from core ADR-0081) |
   | PR acceptance metric | Real `docs/specs/pr-acceptance-metric.md` (must contain `## Definition` and `## Rules` — the gate pins them) + alias `docs/metrics.md` → `specs/pr-acceptance-metric.md` |
   | PR review rubric | Real `docs/specs/pr-review-rubric.md` (rows = the repo's actual verifiable gates) + alias `docs/review-rubric.md` → `specs/pr-review-rubric.md` |
   | Quality dashboard | Real `docs/design/quality-loop.md` (declare→review→gate→learn→observe, wired to the repo's real CI) + alias `docs/quality.md` → `design/quality-loop.md` |
   | Layered safety / mechanical enforcement / structural gates | One `.claude/settings.json` satisfies all of these: deny `gh pr merge`, `gh pr review --approve`, `gh release`, `git push origin main`, force-push, `.env`/secrets reads; ask on `git push` and `gh workflow run` (copy core's) |
   | Session summary | `.claude/session-summary.md` (current state / last landed / next) |

5. **Wire the gate.** Copy core's
   [`scripts/check-docs.mjs`](https://github.com/frostyard/core/blob/main/scripts/check-docs.mjs) and adapt
   only: the `SKIP_DIRS` set (add the repo's build-output dirs) and the
   link-checked file list. It fails CI on any broken or repo-escaping
   symlink, unindexed doc, or dead relative link. Add a `docs-gate` job
   (`node scripts/check-docs.mjs`) to the repo's existing CI workflow,
   matching its existing style.

6. **Record the decision.** New repo-local ADR from `docs/adr/TEMPLATE.md`
   (next free number): the full alias table, the directory-criteria rule,
   "aliases are not docs" (no index entries, no cross-link obligations —
   the canonical target carries those). Retain the contingency for the
   remaining file aliases: if the evaluator rejects one, use a real stub
   pointing at the canonical doc. The separate contributor guide is not a
   stub or part of that contingency. Index the ADR and new docs in the four
   `docs/` categories (never the aliases) in `docs/README.md`.

7. **Verify like the evaluator, then like CI.**
   - `node scripts/check-docs.mjs` — all rates 1.0.
   - `git ls-files -s | awk '$1=="120000"'` — exactly the alias set.
     Inspect the relative targets of the retained aliases and confirm they
     resolve to the right canonical files or directories.
   - For an adopting repository, inspect the exact candidate tree:
     `CONTRIBUTING.md` is mode `100644`, not `120000`, and opens from
     `README.md` and `AGENTS.md`; `AGENTS.md` still holds the full agent
     instructions. Check the guide renders as a document rather than
     showing an alias target.
   - `gh api "repos/frostyard/<repo>/contents/<path>?ref=<branch>" --jq
     .type` checks presence for file criteria and that directory criteria
     list their tree. A resolvable file alias can also return `file`;
     use the tree mode, not this response, to prove which paths are
     regular files.
   - The repo's own build gate (`make ci`, or build+fmt+lint+test).
   - One PR: criterion→path table in the body, `Closes #N` per ACMM issue
     only, and the Windows note (checkouts need `core.symlinks=true` or
     WSL; GitHub's web renderer shows a symlinked `.md` as its target
     path).

## Pitfalls

- **A symlinked directory criterion.** The trees API shows mode 120000 as
  a blob; the criterion may not count it. Real tree with a README, payload
  symlinked inside.
- **Pinning the linter config surfaces pre-existing failures.** That means
  the gate was already red (verify: run with `--no-config` and compare) —
  fix the findings in the same PR; never loosen the config to hide them.
- **Three governance issues, one file.** Layered safety, mechanical
  enforcement, and structural gates all accept `.claude/settings.json` —
  don't invent three artifacts.
- **Editing an alias.** Content changes for a retained alias land on its
  canonical target. The ADR's table, including any amendments, is the
  registry. The docs gate catches broken or escaping links, not a wrong
  in-repo target or a guide that is still a valid symlink. Check modes and
  targets separately.
- **Closing too much.** ACMM ranges can interleave real engineering issues
  and already-merged PRs; the conformance PR closes file-existence criteria
  only.
- **Forked repos:** every `gh` command needs an explicit
  `--repo frostyard/<repo>` or it may target the upstream parent.
