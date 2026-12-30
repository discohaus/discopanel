import { wsClient } from '$lib/stores/websocket.svelte';
import { create } from '@bufbuild/protobuf';
import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
import {
	GetCommandCompletionsRequestSchema,
	IsCommandCompletionAvailableRequestSchema,
	type CommandToken
} from '$lib/proto/discopanel/v1/server_pb';
import { CompletionSession, type CompletionViewState } from './completion-session.ts';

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
	state: CompletionViewState<CommandToken> = $state.raw()!;
	readonly session: CompletionSession<CommandToken>;

	constructor() {
		this.session = new CompletionSession<CommandToken>({
			initialEnabled: loadInitialEnabled(),
			fetcher: wsClient.completions.forConsole(async (serverId, command, cursor, signal) => {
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
					status: res.status
				};
			}),
			availabilityChecker: async (serverId, signal) => {
				const req = create(IsCommandCompletionAvailableRequestSchema, { id: serverId });
				const res = await rpcClient.server.isCommandCompletionAvailable(req, {
					...silentCallOptions,
					signal
				});
				return res.unsupported ? 'unsupported' : res.available;
			},
			onChange: (state) => {
				this.state = state;
			}
		});
		this.state = this.session.state;
	}

	toggleEnabled(): void {
		persistEnabled(this.session.toggleEnabled());
	}
}
