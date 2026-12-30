import { Code, ConnectError } from '@connectrpc/connect';
import type { AvailabilityChecker, CompletionTimerAdapter } from './completion-session.ts';

export type Availability = boolean | 'unsupported';

export class CompletionAvailability {
	private timer: unknown = null;
	private controller: AbortController | null = null;
	private readonly check: AvailabilityChecker;
	private readonly timers: CompletionTimerAdapter;
	private readonly delays: readonly number[];
	private readonly receive: (result: Availability) => void;

	constructor(
		check: AvailabilityChecker,
		timers: CompletionTimerAdapter,
		receive: (result: Availability) => void,
		delays: readonly number[] = [1500, 3000, 6000]
	) {
		this.check = check;
		this.timers = timers;
		this.delays = delays;
		this.receive = receive;
	}

	cancel(): void {
		this.controller?.abort();
		this.controller = null;
		if (this.timer !== null) this.timers.clearTimeout(this.timer);
		this.timer = null;
	}

	start(serverId: string, delayed = false): void {
		this.cancel();
		const controller = (this.controller = new AbortController());
		const poll = async (index: number) => {
			if (controller.signal.aborted) return;
			this.timer = null;
			let result: Availability;
			let denied = false;
			try {
				result = await this.check(serverId, controller.signal);
			} catch (error) {
				if (error instanceof ConnectError && error.code === Code.PermissionDenied) {
					result = 'unsupported';
					denied = true;
				} else {
					result = false;
				}
			}
			if (controller.signal.aborted) return;
			this.receive(result);
			if (result !== true && !denied && !controller.signal.aborted) schedule(index);
		};
		const schedule = (index: number) => {
			// Slow down after startup. Runtime reconnect or JVM support can arrive without a status change.
			this.timer = this.timers.setTimeout(() => void poll(index + 1), this.delays[index] ?? 30000);
		};
		if (delayed) schedule(0);
		else void poll(0);
	}
}
