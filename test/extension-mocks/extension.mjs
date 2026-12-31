// Minimal stand-in for resource:///org/gnome/shell/extensions/extension.js:
// the Extension base class, enough for cmd/extension/extension.js to subclass.
export class Extension {
    constructor(metadata = {}) {
        this.metadata = metadata;
    }
}
