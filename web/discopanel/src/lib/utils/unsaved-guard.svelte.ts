import { beforeNavigate } from '$app/navigation';

const DEFAULT_MESSAGE = 'You have unsaved changes. Leave without saving them?';

// Prompts before navigation discards unsaved changes
export function guardUnsavedChanges(isDirty: () => boolean, message = DEFAULT_MESSAGE): void {
	beforeNavigate((nav) => {
		if (!isDirty()) return;
		if (nav.type === 'leave') {
			// Cancelling leave triggers the browser unload prompt
			nav.cancel();
			return;
		}
		// Allow same-page hash navigation without prompting
		if (
			nav.from &&
			nav.to &&
			nav.from.url.pathname === nav.to.url.pathname &&
			nav.from.url.search === nav.to.url.search
		) {
			return;
		}
		if (!window.confirm(message)) nav.cancel();
	});
}
