### Fixed
- `intuneme destroy` keeps downloads, browser profiles and other files unrelated to enrollment. It tells you what it could not remove. If `~/Intune/` is a shortcut to another folder, `intuneme destroy --all` removes only the shortcut and tells you where the files remain.
