// Minimal stand-in for resource:///org/gnome/shell/ui/main.js: the Quick
// Settings panel slot where the extension adds its indicator.
// Use reset() between tests, added() for indicators that reached the panel,
// and attempted() for every indicator handed to addExternalIndicator().

const addedIndicators = [];
const attemptedIndicators = [];
let addError = null;

export const panel = {
    statusArea: {
        quickSettings: {
            addExternalIndicator(indicator) {
                attemptedIndicators.push(indicator);
                if (addError)
                    throw addError;
                addedIndicators.push(indicator);
            },
        },
    },
};

/** Make the next addExternalIndicator() calls throw this error, or null to succeed. */
export function setAddError(error) {
    addError = error;
}

/** The indicators that were added to the panel since the last reset(). */
export function added() {
    return addedIndicators;
}

/** Every indicator passed to addExternalIndicator() since the last reset(). */
export function attempted() {
    return attemptedIndicators;
}

/** Forget the recorded indicators and clear the error. */
export function reset() {
    addedIndicators.length = 0;
    attemptedIndicators.length = 0;
    addError = null;
}
