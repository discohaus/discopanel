import type { CompletionFetcher, CompletionResponse } from './completion-session.ts';
import type { CompletionToken } from './apply-completion.ts';

interface Query {
	serverId: string;
	command: string;
	cursor: number;
	requestId: number;
	consoleId: number;
}

type Reply<T extends CompletionToken> = CompletionResponse<T> &
	Omit<Query, 'consoleId' | 'cursor'> & { cursor?: number };

// One request namespace per socket, one cancellation scope per console.
export class CompletionTransport<T extends CompletionToken> {
	private legacy = false;
	private nextId = 0;
	private nextConsole = 0;
	private pending = new Map<number, (reply?: Reply<T>) => void>();
	private readonly send: (query: Query) => boolean;
	private readonly timeoutMs: number;

	constructor(send: (query: Query) => boolean, timeoutMs = 2250) {
		this.send = send;
		// Allow the panel's two-second agent deadline to answer before retrying.
		this.timeoutMs = timeoutMs;
	}

	receive(reply: Reply<T>): void {
		// Old panels omit both fields. Their replies cannot be correlated safely.
		if (!reply.requestId && !reply.status) {
			this.legacy = true;
			this.releasePending();
			return;
		}
		this.pending.get(reply.requestId)?.(reply);
	}

	disconnect(): void {
		this.legacy = false;
		this.releasePending();
	}

	private releasePending(): void {
		for (const finish of this.pending.values()) finish();
	}

	forConsole(rpc: CompletionFetcher<T>): CompletionFetcher<T> {
		const consoleId = ++this.nextConsole;
		return async (serverId, command, cursor, signal) => {
			signal.throwIfAborted();
			if (this.legacy) return rpc(serverId, command, cursor, signal);
			this.nextId = this.nextId === 0xffffffff ? 1 : this.nextId + 1;
			const requestId = this.nextId;
			const reply = await new Promise<Reply<T> | undefined>((resolve) => {
				const abort = () => finish();
				const finish = (value?: Reply<T>) => {
					clearTimeout(timer);
					signal.removeEventListener('abort', abort);
					this.pending.delete(requestId);
					resolve(value);
				};
				const timer = setTimeout(abort, this.timeoutMs);
				signal.addEventListener('abort', abort, { once: true });
				this.pending.set(requestId, finish);
				try {
					if (!this.send({ requestId, consoleId, serverId, command, cursor })) finish();
				} catch {
					finish();
				}
			});
			signal.throwIfAborted();
			if (
				reply &&
				reply.serverId === serverId &&
				reply.command === command &&
				reply.cursor === cursor &&
				reply.status !== 0
			)
				return reply;
			return rpc(serverId, command, cursor, signal);
		};
	}
}
