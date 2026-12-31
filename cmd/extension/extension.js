import GObject from 'gi://GObject';
import * as Main from 'resource:///org/gnome/shell/ui/main.js';
import * as QuickSettings from 'resource:///org/gnome/shell/ui/quickSettings.js';

import {Extension} from 'resource:///org/gnome/shell/extensions/extension.js';
import {IntuneToggle} from './quickToggle.js';
import {ContainerManager} from './containerManager.js';

const IntuneIndicator = GObject.registerClass(
class IntuneIndicator extends QuickSettings.SystemIndicator {
    _init(extensionObject) {
        super._init();
        this._destroyed = false;
        this._manager = null;
        this._toggle = null;

        try {
            this._manager = new ContainerManager();
            this._toggle = new IntuneToggle(this._manager);
        } catch (e) {
            this.destroy();
            throw e;
        }
        this.quickSettingsItems.push(this._toggle);
    }

    destroy() {
        if (this._destroyed)
            return;
        this._destroyed = true;

        const items = this.quickSettingsItems;
        this.quickSettingsItems = [];
        for (const item of items)
            item.destroy();

        this._toggle = null;
        if (this._manager) {
            this._manager.destroy();
            this._manager = null;
        }
        super.destroy();
    }
});

export default class IntuneExtension extends Extension {
    enable() {
        const indicator = new IntuneIndicator(this);
        try {
            Main.panel.statusArea.quickSettings.addExternalIndicator(indicator);
        } catch (e) {
            indicator.destroy();
            throw e;
        }
        this._indicator = indicator;
    }

    disable() {
        if (!this._indicator)
            return;
        const indicator = this._indicator;
        this._indicator = null;
        indicator.destroy();
    }
}
