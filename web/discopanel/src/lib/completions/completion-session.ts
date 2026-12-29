import { CompletionRequests } from './completion-requests.ts';
import { CompletionAvailability, type Availability } from './completion-availability.ts';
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
	UNAVAILABLE: 3,
	UNSUPPORTED: 4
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

export type AvailabilityChecker = (serverId: string, signal: AbortSignal) => Promise<Availability>;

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

const IGNORED_CURSOR_KEYS = new Set(['Escape', 'Enter', 'Tab', 'Shift', 'Control', 'Alt', 'Meta']);

const defaultTimers: CompletionTimerAdapter = {
	setTimeout: (callback, ms) => globalThis.setTimeout(callback, ms),
	clearTimeout: (id) => globalThis.clearTimeout(id as ReturnType<typeof setTimeout>)
};

export class CompletionSession<TToken extends CompletionToken = CompletionToken> {
	private readonly requests: CompletionRequests<TToken>;
	private readonly availability: CompletionAvailability;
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

	private dismissedAt: { command: string; cursor: number } | null = null;

	constructor(options: CompletionSessionOptions<TToken>) {
		this._enabled = options.initialEnabled ?? true;
		this.onChange = options.onChange;
		const timers = options.timers ?? defaultTimers;
		this.requests = new CompletionRequests(
			options.fetcher,
			timers,
			options.debounceMs ?? DEFAULT_DEBOUNCE_MS
		);
		this.availability = new CompletionAvailability(
			options.availabilityChecker,
			timers,
			(result) => {
				this._supported = result === true;
				if (!this._supported) {
					this.requests.cancel();
					this.clearSnapshotState();
					this._status =
						result === 'unsupported' ? CompletionStatus.UNSUPPORTED : CompletionStatus.UNAVAILABLE;
				} else if (
					this._status === CompletionStatus.UNSUPPORTED ||
					this._status === CompletionStatus.UNAVAILABLE
				) {
					this._status = CompletionStatus.UNSPECIFIED;
				}
				this.emit();
			},
			options.availabilityRetryDelaysMs
		);
	}

	refreshAvailability(): void {
		if (this.serverId && this.canSend && !this.destroyed) this.availability.start(this.serverId);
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

		if (serverChanged || !serverId || !canSend) {
			this.availability.cancel();
			this._supported = false;
			this.reset();
		}
		this.refreshAvailability();
	}

	destroy(): void {
		if (this.destroyed) return;
		this.destroyed = true;
		this.requests.cancel();
		this.availability.cancel();
		this._snapshot = null;
		this._selectedIndex = 0;
		this._status = CompletionStatus.UNSPECIFIED;
		this.dismissedAt = null;
		this.emit();
	}

	reset(): void {
		this.requests.cancel();
		this.dismissedAt = null;
		this._snapshot = null;
		this._selectedIndex = 0;
		this._status = CompletionStatus.UNSPECIFIED;
		this.emit();
	}

	toggleEnabled(): boolean {
		this._enabled = !this._enabled;
		if (!this._enabled) {
			this.requests.cancel();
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
			this.requests.cancel();
			this.emit();
			return;
		}

		if (this.isDismissedAt(cmd, clampedCursor)) {
			this.requests.cancel();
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
			this.requests.target &&
			this.requests.target.command === cmd &&
			this.requests.target.cursor === clampedCursor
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
		if (e.ctrlKey || e.metaKey || e.altKey || (e.key === 'Tab' && (e.shiftKey || !cmd.trim()))) {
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
			if (this.requests.target !== null) {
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

		this.requests.cancel();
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
		this.requests.cancel();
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

	private clearSnapshotState(): void {
		this._snapshot = null;
		this._selectedIndex = 0;
	}

	private scheduleRequest(cmd: string, cursor: number, immediate: boolean): void {
		this.requests.schedule(this.serverId, cmd, cursor, immediate, (res, denied) => {
			this.clearSnapshotState();
			if (denied) {
				this._supported = false;
				this._status = CompletionStatus.UNSUPPORTED;
				this.availability.cancel();
				this.emit();
				return;
			}
			this._status = res?.status ?? CompletionStatus.UNAVAILABLE;
			if (
				this._status === CompletionStatus.UNAVAILABLE ||
				this._status === CompletionStatus.UNSUPPORTED
			) {
				this._supported = false;
				this.availability.start(this.serverId, true);
			} else if (
				res &&
				res.status === CompletionStatus.READY &&
				(res.tokens.length || res.usageHints.length)
			) {
				this._snapshot = {
					command: cmd,
					cursor,
					tokens: res.tokens,
					usageHints: res.usageHints,
					replaceStart: res.replaceStart,
					replaceEnd: res.replaceEnd
				};
			}
			this.emit();
		});
	}
}
