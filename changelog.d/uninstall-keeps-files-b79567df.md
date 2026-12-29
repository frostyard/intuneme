### Fixed
- `intuneme destroy` now skips enrollment cleanup in linked folders and tells you what it skipped or could not remove. If `~/Intune/` is a link to another folder, `intuneme destroy --all` removes only the link and tells you where the files remain.
