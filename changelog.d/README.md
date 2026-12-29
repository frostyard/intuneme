# Changelog fragments

A fragment is a release note for the people who use intuneme. There is one
stream, `stable`, declared in `.github/changelog.json` with the paths the check
covers.

## Grammar

One UTF-8 Markdown file per pull request, directly in this directory, named
`<topic>-<8-hex>.md`: a lowercase topic of letters and digits joined by hyphens,
then a random 8-hex suffix.

```markdown
### Fixed
- The Updates page no longer offers an update that is already installed.
```

Use at least one of `### Added`, `### Changed`, `### Deprecated`,
`### Removed`, `### Fixed` or `### Security`. Each group appears at most once
and has at least one single-line `- ` bullet. Other headings, empty bullets,
continuation lines and the placeholder words `TODO`, `TBD`, `FIXME` and `XXX`
are rejected. Write the effect for the person using intuneme, in plain words.

Fragments are public: no agent names, handles or accounts.

## The check

The check covers the CLI, the desktop extension, the container image and packaging,
not docs, tests, or CI. The archived copy of the README is still documentation.

The check is advisory and is not a required status. For a change that users
cannot notice, a repository owner or designated maintainer applies the
`no-changelog` label and records the reason in the pull request.

```bash
make changelog-check BASE=origin/main   # strict check of the fragments
make test-changelog                     # fixtures of the tool
```

## Release notes

On a `vMAJOR.MINOR.PATCH` tag, `scripts/release-notes.sh` renders the fragments
added since the previous such tag, and the release uses them in place of the
generated commit list. When it renders nothing, as when a fragment is invalid,
the generated list is used.

To preview the notes of a release, without tagging or publishing anything:

```bash
node scripts/changelog.mjs render \
  --manifest .github/changelog.json \
  --stream stable \
  --base v0.26.0 --end HEAD \
  --version 0.27.0 --date 2026-12-29
```
