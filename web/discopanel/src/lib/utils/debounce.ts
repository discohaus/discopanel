export interface DebounceOptions {
	leading?: boolean;
	trailing?: boolean;
}

export interface DebouncedFunction<Args extends unknown[]> {
	(...args: Args): void;
	cancel(): void;
}

export function debounce<Args extends unknown[]>(
	fn: (...args: Args) => unknown,
	wait: number,
	options: DebounceOptions = {}
): DebouncedFunction<Args> {
	const { leading = false, trailing = true } = options;
	let timer: ReturnType<typeof setTimeout> | undefined;
	let pendingArgs: Args | undefined;

	const debounced = (...args: Args): void => {
		const callNow = leading && timer === undefined;

		if (timer !== undefined) {
			clearTimeout(timer);
		}

		if (trailing && !callNow) {
			pendingArgs = args;
		}

		timer = setTimeout(() => {
			timer = undefined;
			if (trailing && pendingArgs !== undefined) {
				const callArgs = pendingArgs;
				pendingArgs = undefined;
				fn(...callArgs);
			}
		}, wait);

		if (callNow) {
			fn(...args);
		}
	};

	debounced.cancel = (): void => {
		if (timer !== undefined) {
			clearTimeout(timer);
			timer = undefined;
		}
		pendingArgs = undefined;
	};

	return debounced;
}
