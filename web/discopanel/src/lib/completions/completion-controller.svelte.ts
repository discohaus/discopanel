import { create } from '@bufbuild/protobuf';
import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
import {
	GetCommandCompletionsRequestSchema,
	IsCommandCompletionAvailableRequestSchema,
	type CommandToken
} from '$lib/proto/discopanel/v1/server_pb';
import type { AppliedCompletion, CompletionSnapshot } from './apply-completion.ts';
import {
	CompletionSession,
	CompletionStatus,
	type CompletionKeydownHandlers,
	type CompletionStatusValue,
	type CompletionViewState,
	type KeydownEventLike
} from './completion-session.ts';

const STORAGE_KEY = 'discopanel_completion_enabled';

function loadInitialEnabled(): boolean {
	if (typeof window === 'undefined') return true;
	try {
		return window.localStorage.getItem(STORAGE_KEY) !== 'false';
	} catch {
		return true;
	}
}

function persistEnabled(enabled: boolean): void {
	if (typeof window === 'undefined') return;
	try {
		window.localStorage.setItem(STORAGE_KEY, String(enabled));
	} catch {
		// Ignore storage errors in restricted browsing contexts
	}
}

export class CompletionController {
	tokens = $state<CommandToken[]>([]);
	usageHints = $state<string[]>([]);
	selectedIndex = $state(0);
	visible = $state(false);
	enabled = $state(loadInitialEnabled());
	supported = $state(false);
	status = $state<CompletionStatusValue>(CompletionStatus.UNSPECIFIED);
	snapshot = $state<CompletionSnapshot<CommandToken> | null>(null);

	private readonly session: CompletionSession<CommandToken>;

	constructor() {
		this.session = new CompletionSession<CommandToken>({
			initialEnabled: this.enabled,
			fetcher: async (serverId, command, cursor, signal) => {
				const req = create(GetCommandCompletionsRequestSchema, {
					id: serverId,
					command,
					cursor
				});
				const res = await rpcClient.server.getCommandCompletions(req, {
					...silentCallOptions,
					signal
				});
				return {
					tokens: res.tokens,
					usageHints: res.usageHints,
					replaceStart: res.replaceStart,
					replaceEnd: res.replaceEnd,
					status: res.status as CompletionStatusValue
				};
			},
			availabilityChecker: async (serverId, signal) => {
				const req = create(IsCommandCompletionAvailableRequestSchema, { id: serverId });
				const res = await rpcClient.server.isCommandCompletionAvailable(req, {
					...silentCallOptions,
					signal
				});
				return res.available;
			},
			onChange: (state) => this.syncState(state)
		});
	}

	private syncState(state: CompletionViewState<CommandToken>): void {
		this.tokens = state.tokens;
		this.usageHints = state.usageHints;
		this.selectedIndex = state.selectedIndex;
		this.visible = state.visible;
		this.enabled = state.enabled;
		this.supported = state.supported;
		this.status = state.status;
		this.snapshot = state.snapshot;
	}

	setServerContext(serverId: string, serverStatus: number, canSend: boolean): void {
		this.session.setServerContext(serverId, serverStatus, canSend);
	}

	destroy(): void {
		this.session.destroy();
	}

	reset(): void {
		this.session.reset();
	}

	toggleEnabled(): boolean {
		const next = this.session.toggleEnabled();
		persistEnabled(next);
		return next;
	}

	onInputChange(cmd: string, cursor: number): void {
		this.session.onInputChange(cmd, cursor);
	}

	onCursorMove(cmd: string, cursor: number, key?: string): void {
		this.session.onCursorMove(cmd, cursor, key);
	}

	onKeydown(
		e: KeydownEventLike,
		cmd: string,
		cursor: number,
		handlers: CompletionKeydownHandlers
	): boolean {
		return this.session.onKeydown(e, cmd, cursor, handlers);
	}

	selectToken(token: CommandToken, cmd: string, cursor: number): AppliedCompletion | null {
		return this.session.selectToken(token, cmd, cursor);
	}

	requestNow(cmd: string, cursor: number): void {
		this.session.requestNow(cmd, cursor);
	}
}
