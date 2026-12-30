import { Code, ConnectError } from '@connectrpc/connect';
import type { CompletionToken } from './apply-completion.ts';
import type {
	CompletionFetcher,
	CompletionResponse,
	CompletionTimerAdapter
} from './completion-session.ts';

export class CompletionRequests<T extends CompletionToken> {
	private timer: unknown = null;
	private controller: AbortController | null = null;
	target: { command: string; cursor: number } | null = null;
	private readonly fetcher: CompletionFetcher<T>;
	private readonly timers: CompletionTimerAdapter;
	private readonly debounceMs: number;

	constructor(fetcher: CompletionFetcher<T>, timers: CompletionTimerAdapter, debounceMs: number) {
		this.fetcher = fetcher;
		this.timers = timers;
		this.debounceMs = debounceMs;
	}

	cancel(): void {
		if (this.timer !== null) this.timers.clearTimeout(this.timer);
		this.timer = null;
		this.controller?.abort();
		this.controller = null;
		this.target = null;
	}

	schedule(
		serverId: string,
		command: string,
		cursor: number,
		immediate: boolean,
		receive: (response: CompletionResponse<T> | undefined, denied: boolean) => void
	): void {
		this.cancel();
		this.target = { command, cursor };
		const controller = (this.controller = new AbortController());
		const run = async () => {
			if (controller.signal.aborted) return;
			this.timer = null;
			let result: CompletionResponse<T> | undefined;
			let denied = false;
			try {
				result = await this.fetcher(serverId, command, cursor, controller.signal);
			} catch (error) {
				if (error instanceof ConnectError && error.code === Code.PermissionDenied) {
					denied = true;
				}
				/* Other transport failures clear the current suggestions and trigger an availability recheck. */
			}
			if (controller.signal.aborted) return;
			this.controller = null;
			this.target = null;
			receive(result, denied);
		};
		if (immediate || this.debounceMs <= 0) void run();
		else this.timer = this.timers.setTimeout(() => void run(), this.debounceMs);
	}
}
