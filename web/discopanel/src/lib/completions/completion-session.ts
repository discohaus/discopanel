import {
	applyCompletion,
	clampCursor,
	type AppliedCompletion,
	type CompletionSnapshot,
	type CompletionToken
} from './apply-completion.ts';

export const CompletionStatus = {
	UNSPECIFIED: 0,
	READY: 1,
	NOT_READY: 2,
	UNAVAILABLE: 3
} as const;

export type CompletionStatusValue = (typeof CompletionStatus)[keyof typeof CompletionStatus];

export interface CompletionResponse<TToken extends CompletionToken = CompletionToken> {
	tokens: TToken[];
	usageHints: string[];
	replaceStart: number;
	replaceEnd: number;
	status: CompletionStatusValue;
}

export type CompletionFetcher<TToken extends CompletionToken = CompletionToken> = (
	serverId: string,
	command: string,
	cursor: number,
	signal: AbortSignal
) => Promise<CompletionResponse<TToken>>;

export type AvailabilityChecker = (serverId: string, signal: AbortSignal) => Promise<boolean>;

export interface CompletionTimerAdapter {
	setTimeout(callback: () => void, ms: number): unknown;
	clearTimeout(id: unknown): void;
}

export interface KeydownEventLike {
	key: string;
	ctrlKey?: boolean;
	metaKey?: boolean;
	altKey?: boolean;
	shiftKey?: boolean;
	preventDefault(): void;
}

export interface CompletionKeydownHandlers {
	onApply: (result: AppliedCompletion) => void;
}

export interface CompletionViewState<TToken extends CompletionToken = CompletionToken> {
	tokens: TToken[];
	usageHints: string[];
	selectedIndex: number;
	visible: boolean;
	enabled: boolean;
	supported: boolean;
	status: CompletionStatusValue;
	snapshot: CompletionSnapshot<TToken> | null;
}

export interface CompletionSessionOptions<TToken extends CompletionToken = CompletionToken> {
	fetcher: CompletionFetcher<TToken>;
	availabilityChecker: AvailabilityChecker;
	initialEnabled?: boolean;
	debounceMs?: number;
	availabilityRetryDelaysMs?: readonly number[];
	timers?: CompletionTimerAdapter;
	onChange?: (state: CompletionViewState<TToken>) => void;
}

const DEFAULT_DEBOUNCE_MS = 60;
const DEFAULT_AVAILABILITY_RETRY_DELAYS_MS = [1500, 3000, 6000] as const;

const IGNORED_CURSOR_KEYS = new Set(['Escape', 'Enter', 'Tab', 'Shift', 'Control', 'Alt', 'Meta']);

const defaultTimers: CompletionTimerAdapter = {
	setTimeout: (callback, ms) => globalThis.setTimeout(callback, ms),
	clearTimeout: (id) => globalThis.clearTimeout(id as ReturnType<typeof setTimeout>)
};

function isAbortError(error: unknown, signal?: AbortSignal): boolean {
	if (signal?.aborted) return true;
	if (!error || typeof error !== 'object') return false;
	const err = error as { name?: unknown; code?: unknown };
	if (err.name === 'AbortError') return true;
	// ConnectError with Code.Canceled === 1
	if (err.name === 'ConnectError' && err.code === 1) return true;
	return false;
}

export class CompletionSession<TToken extends CompletionToken = CompletionToken> {
	private readonly fetcher: CompletionFetcher<TToken>;
	private readonly availabilityChecker: AvailabilityChecker;
	private readonly debounceMs: number;
	private readonly availabilityRetryDelaysMs: readonly number[];
	private readonly timers: CompletionTimerAdapter;
	private readonly onChange?: (state: CompletionViewState<TToken>) => void;

	private serverId = '';
	private serverStatus: number | null = null;
	private canSend = false;
	private contextInitialized = false;
	private destroyed = false;

	private _enabled: boolean;
	private _supported = false;
	private _status: CompletionStatusValue = CompletionStatus.UNSPECIFIED;
	private _snapshot: CompletionSnapshot<TToken> | null = null;
	private _selectedIndex = 0;

	private debounceTimer: unknown = null;
	private inFlightAbort: AbortController | null = null;
	private requestGeneration = 0;
	private pendingTarget: { command: string; cursor: number } | null = null;
	private dismissedAt: { command: string; cursor: number } | null = null;

	private availabilityGeneration = 0;
	private availabilityAbort: AbortController | null = null;
	private availabilityRetryTimer: unknown = null;

	constructor(options: CompletionSessionOptions<TToken>) {
		this.fetcher = options.fetcher;
		this.availabilityChecker = options.availabilityChecker;
		this._enabled = options.initialEnabled ?? true;
		this.debounceMs = options.debounceMs ?? DEFAULT_DEBOUNCE_MS;
		this.availabilityRetryDelaysMs =
			options.availabilityRetryDelaysMs ?? DEFAULT_AVAILABILITY_RETRY_DELAYS_MS;
		this.timers = options.timers ?? defaultTimers;
		this.onChange = options.onChange;
	}

	get tokens(): TToken[] {
		return this._snapshot?.tokens ?? [];
	}

	get usageHints(): string[] {
		return this._snapshot?.usageHints ?? [];
	}

	get selectedIndex(): number {
		return this._selectedIndex;
	}

	get visible(): boolean {
		return (
			this._snapshot !== null &&
			(this._snapshot.tokens.length > 0 || this._snapshot.usageHints.length > 0)
		);
	}

	get enabled(): boolean {
		return this._enabled;
	}

	get supported(): boolean {
		return this._supported;
	}

	get status(): CompletionStatusValue {
		return this._status;
	}

	get snapshot(): CompletionSnapshot<TToken> | null {
		return this._snapshot;
	}

	get state(): CompletionViewState<TToken> {
		return {
			tokens: this.tokens,
			usageHints: this.usageHints,
			selectedIndex: this._selectedIndex,
			visible: this.visible,
			enabled: this._enabled,
			supported: this._supported,
			status: this._status,
			snapshot: this._snapshot
		};
	}

	private get canRequest(): boolean {
		return (
			!this.destroyed && Boolean(this.serverId) && this._supported && this._enabled && this.canSend
		);
	}

	private emit(): void {
		this.onChange?.(this.state);
	}

	setServerContext(serverId: string, serverStatus: number, canSend: boolean): void {
		if (this.destroyed) return;
		if (
			this.contextInitialized &&
			this.serverId === serverId &&
			this.serverStatus === serverStatus &&
			this.canSend === canSend
		) {
			return;
		}

		const serverChanged = !this.contextInitialized || this.serverId !== serverId;
		this.contextInitialized = true;
		this.serverId = serverId;
		this.serverStatus = serverStatus;
		this.canSend = canSend;

		if (serverChanged) {
			this.cancelPendingRequest();
			this._snapshot = null;
			this._selectedIndex = 0;
			this._status = CompletionStatus.UNSPECIFIED;
			this.dismissedAt = null;
			this.cancelAvailabilityCheck();
			this._supported = false;
			this.emit();
		} else if (!canSend) {
			this.cancelPendingRequest();
			this.clearSnapshotState();
			this.dismissedAt = null;
			this.cancelAvailabilityCheck();
			this.emit();
		}

		if (!serverId) {
			this.cancelAvailabilityCheck();
			if (this._supported) {
				this._supported = false;
				this.emit();
			}
			return;
		}

		this.startAvailabilityCheck(0);
	}

	destroy(): void {
		if (this.destroyed) return;
		this.destroyed = true;
		this.cancelPendingRequest();
		this.cancelAvailabilityCheck();
		this._snapshot = null;
		this._selectedIndex = 0;
		this._status = CompletionStatus.UNSPECIFIED;
		this.dismissedAt = null;
		this.emit();
	}

	reset(): void {
		this.cancelPendingRequest();
		this.dismissedAt = null;
		this._snapshot = null;
		this._selectedIndex = 0;
		this._status = CompletionStatus.UNSPECIFIED;
		this.emit();
	}

	toggleEnabled(): boolean {
		this._enabled = !this._enabled;
		if (!this._enabled) {
			this.cancelPendingRequest();
			this.dismissedAt = null;
			this._snapshot = null;
			this._selectedIndex = 0;
		}
		this.emit();
		return this._enabled;
	}

	onInputChange(cmd: string, cursor: number): void {
		const clampedCursor = clampCursor(cmd, cursor);

		// Invalidate snapshot whenever command or cursor diverges
		if (!this.isSnapshotCurrent(cmd, clampedCursor)) {
			this.clearSnapshotState();
		}

		if (
			this.dismissedAt &&
			(this.dismissedAt.command !== cmd || this.dismissedAt.cursor !== clampedCursor)
		) {
			this.dismissedAt = null;
		}

		if (!this.canRequest || !cmd.trim()) {
			this.cancelPendingRequest();
			this.emit();
			return;
		}

		if (this.isDismissedAt(cmd, clampedCursor)) {
			this.cancelPendingRequest();
			this.emit();
			return;
		}

		this.emit();
		this.scheduleRequest(cmd, clampedCursor, false);
	}

	onCursorMove(cmd: string, cursor: number, key?: string): void {
		if (key && IGNORED_CURSOR_KEYS.has(key)) {
			return;
		}

		const clampedCursor = clampCursor(cmd, cursor);

		if (this.isDismissedAt(cmd, clampedCursor)) {
			return;
		}

		if (!this.canRequest || !cmd.trim()) {
			if (!this.isSnapshotCurrent(cmd, clampedCursor)) {
				this.clearSnapshotState();
				this.emit();
			}
			return;
		}

		// Already displaying or fetching completions for this exact command & cursor
		if (this.isSnapshotCurrent(cmd, clampedCursor)) {
			return;
		}
		if (
			this.pendingTarget &&
			this.pendingTarget.command === cmd &&
			this.pendingTarget.cursor === clampedCursor
		) {
			return;
		}

		this.dismissedAt = null;
		this.clearSnapshotState();
		this.emit();
		this.scheduleRequest(cmd, clampedCursor, false);
	}

	onKeydown(
		e: KeydownEventLike,
		cmd: string,
		cursor: number,
		handlers: CompletionKeydownHandlers
	): boolean {
		if (e.ctrlKey || e.metaKey || e.altKey) {
			return false;
		}

		const clampedCursor = clampCursor(cmd, cursor);
		const snapshotCurrent = this.isSnapshotCurrent(cmd, clampedCursor);

		// Never allow a stale snapshot to be selected or navigated
		if (this._snapshot !== null && !snapshotCurrent) {
			this.clearSnapshotState();
			this.emit();
		}

		if (snapshotCurrent && this.visible && this._snapshot) {
			const tokens = this._snapshot.tokens;
			if (tokens.length > 0) {
				if (e.key === 'ArrowDown') {
					e.preventDefault();
					this._selectedIndex = (this._selectedIndex + 1) % tokens.length;
					this.emit();
					return true;
				}
				if (e.key === 'ArrowUp') {
					e.preventDefault();
					this._selectedIndex = (this._selectedIndex - 1 + tokens.length) % tokens.length;
					this.emit();
					return true;
				}
				if (e.key === 'Tab') {
					e.preventDefault();
					const token = tokens[this._selectedIndex];
					if (token) {
						const applied = this.selectToken(token, cmd, clampedCursor);
						if (applied) {
							handlers.onApply(applied);
						}
					}
					return true;
				}
			} else if (e.key === 'Tab') {
				// Usage hints are informational only and must not be inserted on Tab
				e.preventDefault();
				return true;
			}

			if (e.key === 'Escape') {
				e.preventDefault();
				this.dismiss(cmd, clampedCursor);
				return true;
			}

			return false;
		}

		if (e.key === 'Escape') {
			if (this.hasPendingRequest()) {
				e.preventDefault();
				this.dismiss(cmd, clampedCursor);
				return true;
			}
			return false;
		}

		if (e.key === 'Tab' && this.canRequest) {
			e.preventDefault();
			this.dismissedAt = null;
			this.requestNow(cmd, clampedCursor);
			return true;
		}

		return false;
	}

	selectToken(token: TToken, cmd: string, cursor: number): AppliedCompletion | null {
		if (!this._snapshot) return null;
		const applied = applyCompletion(cmd, cursor, this._snapshot, token);
		if (!applied) return null;

		this.cancelPendingRequest();
		this.dismissedAt = null;
		this.clearSnapshotState();
		this.emit();

		if (this.canRequest) {
			this.requestNow(applied.command, applied.cursor);
		}
		return applied;
	}

	requestNow(cmd: string, cursor: number): void {
		if (!this.canRequest) return;
		const clampedCursor = clampCursor(cmd, cursor);
		this.dismissedAt = null;
		if (!this.isSnapshotCurrent(cmd, clampedCursor)) {
			this.clearSnapshotState();
			this.emit();
		}
		this.scheduleRequest(cmd, clampedCursor, true);
	}

	private dismiss(cmd: string, clampedCursor: number): void {
		this.cancelPendingRequest();
		this.clearSnapshotState();
		this.dismissedAt = { command: cmd, cursor: clampedCursor };
		this.emit();
	}

	private isDismissedAt(cmd: string, clampedCursor: number): boolean {
		return (
			this.dismissedAt !== null &&
			this.dismissedAt.command === cmd &&
			this.dismissedAt.cursor === clampedCursor
		);
	}

	private isSnapshotCurrent(cmd: string, clampedCursor: number): boolean {
		return (
			this._snapshot !== null &&
			this._snapshot.command === cmd &&
			this._snapshot.cursor === clampedCursor
		);
	}

	private hasPendingRequest(): boolean {
		return this.debounceTimer !== null || this.inFlightAbort !== null;
	}

	private clearSnapshotState(): void {
		this._snapshot = null;
		this._selectedIndex = 0;
	}

	private cancelPendingRequest(): void {
		this.requestGeneration++;
		if (this.debounceTimer !== null) {
			this.timers.clearTimeout(this.debounceTimer);
			this.debounceTimer = null;
		}
		if (this.inFlightAbort) {
			this.inFlightAbort.abort();
			this.inFlightAbort = null;
		}
		this.pendingTarget = null;
	}

	private scheduleRequest(cmd: string, clampedCursor: number, immediate: boolean): void {
		this.cancelPendingRequest();
		const generation = this.requestGeneration;
		const serverId = this.serverId;
		this.pendingTarget = { command: cmd, cursor: clampedCursor };

		if (immediate || this.debounceMs <= 0) {
			void this.executeRequest(serverId, cmd, clampedCursor, generation);
			return;
		}

		this.debounceTimer = this.timers.setTimeout(() => {
			this.debounceTimer = null;
			void this.executeRequest(serverId, cmd, clampedCursor, generation);
		}, this.debounceMs);
	}

	private async executeRequest(
		serverId: string,
		cmd: string,
		clampedCursor: number,
		generation: number
	): Promise<void> {
		if (this.destroyed || generation !== this.requestGeneration || serverId !== this.serverId) {
			return;
		}

		const abortController = new AbortController();
		this.inFlightAbort = abortController;

		try {
			const res = await this.fetcher(serverId, cmd, clampedCursor, abortController.signal);
			if (
				this.destroyed ||
				generation !== this.requestGeneration ||
				abortController.signal.aborted ||
				serverId !== this.serverId
			) {
				return;
			}

			this.inFlightAbort = null;
			this.pendingTarget = null;
			this._status = res.status;

			if (
				res.status === CompletionStatus.UNAVAILABLE ||
				res.status === CompletionStatus.NOT_READY
			) {
				this.clearSnapshotState();
				this.emit();
				return;
			}

			if (res.tokens.length > 0 || res.usageHints.length > 0) {
				this._snapshot = {
					command: cmd,
					cursor: clampedCursor,
					tokens: res.tokens,
					usageHints: res.usageHints,
					replaceStart: res.replaceStart,
					replaceEnd: res.replaceEnd
				};
				this._selectedIndex = 0;
			} else {
				this.clearSnapshotState();
			}
			this.emit();
		} catch (error) {
			if (isAbortError(error, abortController.signal)) {
				return;
			}
			if (this.destroyed || generation !== this.requestGeneration || serverId !== this.serverId) {
				return;
			}
			this.inFlightAbort = null;
			this.pendingTarget = null;
			this.clearSnapshotState();
			this.emit();
		}
	}

	private cancelAvailabilityCheck(): void {
		this.availabilityGeneration++;
		if (this.availabilityRetryTimer !== null) {
			this.timers.clearTimeout(this.availabilityRetryTimer);
			this.availabilityRetryTimer = null;
		}
		if (this.availabilityAbort) {
			this.availabilityAbort.abort();
			this.availabilityAbort = null;
		}
	}

	private startAvailabilityCheck(retryIndex: number): void {
		this.cancelAvailabilityCheck();
		const generation = this.availabilityGeneration;
		const serverId = this.serverId;
		if (!serverId || this.destroyed) return;

		const abortController = new AbortController();
		this.availabilityAbort = abortController;

		void this.availabilityChecker(serverId, abortController.signal)
			.then((available) => {
				if (
					this.destroyed ||
					generation !== this.availabilityGeneration ||
					abortController.signal.aborted ||
					serverId !== this.serverId
				) {
					return;
				}
				this.availabilityAbort = null;
				this.handleAvailabilityResult(available, retryIndex, generation, serverId);
			})
			.catch((error) => {
				if (isAbortError(error, abortController.signal)) {
					return;
				}
				if (
					this.destroyed ||
					generation !== this.availabilityGeneration ||
					serverId !== this.serverId
				) {
					return;
				}
				this.availabilityAbort = null;
				this.handleAvailabilityResult(false, retryIndex, generation, serverId);
			});
	}

	private handleAvailabilityResult(
		available: boolean,
		retryIndex: number,
		generation: number,
		serverId: string
	): void {
		this._supported = available;
		if (!available) {
			this.cancelPendingRequest();
			this.clearSnapshotState();
		}
		this.emit();

		if (!available && this.canSend && retryIndex < this.availabilityRetryDelaysMs.length) {
			const delay = this.availabilityRetryDelaysMs[retryIndex];
			this.availabilityRetryTimer = this.timers.setTimeout(() => {
				this.availabilityRetryTimer = null;
				if (
					this.destroyed ||
					generation !== this.availabilityGeneration ||
					serverId !== this.serverId ||
					!this.canSend
				) {
					return;
				}
				this.startAvailabilityCheck(retryIndex + 1);
			}, delay);
		}
	}
}
