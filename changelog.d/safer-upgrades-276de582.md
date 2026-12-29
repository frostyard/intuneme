### Fixed
- `intuneme recreate` keeps your work enrollment and the files in `~/Intune/`, but not system changes you made inside the container. The previous container stays on disk until the replacement starts successfully, so make sure there is room for both before upgrading.
