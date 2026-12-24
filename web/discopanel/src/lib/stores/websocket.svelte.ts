import { browser } from '$app/environment';
import { get } from 'svelte/store';
import { create, toBinary, fromBinary } from '@bufbuild/protobuf';
import type { LogEntry } from '$lib/proto/discopanel/v1/server_pb';
import type { MetricsSample } from '$lib/proto/discopanel/v1/storage_pb';
import {
	WSMessageType,
	WebSocketClientMessageSchema,
	WebSocketServerMessageSchema,
	AuthMessageSchema,
	SubscribeMessageSchema,
	UnsubscribeMessageSchema,
	CommandMessageSchema,
	CommandCompletionsMessageSchema,
	type WebSocketServerMessage,
	type LogsMessage,
	type LogMessage,
	type MetricsMessage,
	type CommandResultMessage,
	type CommandCompletionsResultMessage
} from '$lib/proto/discopanel/v1/websocket_pb';
import { authStore } from '$lib/stores/auth';

// Keeps the socket unauthorized until the next login
export type ConnectionState =
	| 'disconnected'
	| 'connecting'
	| 'connected'
	| 'authenticated'
	| 'unauthorized';

export interface WebSocketState {
	connectionState: ConnectionState;
	error: string | null;
}

type MessageHandler = (message: WebSocketServerMessage) => void;
type LogHandler = (serverId: string, logs: LogEntry[]) => void;
type LogEntryHandler = (serverId: string, logs: LogEntry[]) => void;
type CommandResultHandler = (result: CommandResultMessage) => void;
type CommandCompletionsResultHandler = (result: CommandCompletionsResultMessage) => void;
type MetricsHandler = (serverId: string, sample: MetricsSample) => void;

class WebSocketClient {
	private socket: WebSocket | null = null;
	private reconnectAttempts = 0;
	private reconnectDelay = 1000;
	private static readonly MAX_RECONNECT_DELAY_MS = 30000;
	private reconnectTimer: ReturnType<typeof setTimeout> | null = null;
	private pingTimer: ReturnType<typeof setInterval> | null = null;
	private shouldReconnect = false;

	// Backoff state for rejected auth sessions
	private static readonly AUTH_RETRY_BASE_MS = 30_000;
	private static readonly AUTH_RETRY_MAX_MS = 5 * 60_000;
	private authRejected = false;
	private authRetryTimer: ReturnType<typeof setTimeout> | null = null;
	private recentRejections: number[] = [];

	constructor() {
		if (browser) {
			// Reconnect immediately when network or tab returns
			window.addEventListener('online', () => this.reconnectNow());
			document.addEventListener('visibilitychange', () => {
				if (document.visibilityState === 'visible') {
					this.reconnectNow();
				}
			});
		}
	}

	private static readonly LOG_FLUSH_INTERVAL_MS = 100;
	private logBuffer = new Map<string, LogEntry[]>();
	private logFlushTimer: ReturnType<typeof setInterval> | null = null;

	state = $state<WebSocketState>({
		connectionState: 'disconnected',
		error: null
	});

	private messageHandlers = new Set<MessageHandler>();
	private logHandlers = new Set<LogHandler>();
	private logEntryHandlers = new Set<LogEntryHandler>();
	private commandResultHandlers = new Set<CommandResultHandler>();
	private commandCompletionsResultHandlers = new Set<CommandCompletionsResultHandler>();
	private metricsHandlers = new Set<MetricsHandler>();

	// Maps serverId to log tail size
	private subscriptions = new Map<string, number>();

	// Maps serverId to active metrics subscriber count
	private metricsSubscriptions = new Map<string, number>();

	connect(): void {
		if (!browser) return;
		this.shouldReconnect = true;
		// Wait for login before retrying a rejected token
		if (this.authRejected) return;
		if (this.socket?.readyState === WebSocket.OPEN) return;
		if (this.state.connectionState === 'connecting') return;

		this.state.connectionState = 'connecting';
		this.state.error = null;

		const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
		const wsUrl = `${protocol}//${window.location.host}/ws`;

		try {
			this.socket = new WebSocket(wsUrl);
			const socket = this.socket;
			this.socket.binaryType = 'arraybuffer';

			this.socket.onopen = () => {
				console.log('[WS] Connected');
				this.state.connectionState = 'connected';
				this.reconnectAttempts = 0;

				// Empty token authenticates as an anonymous session
				const authState = get(authStore);
				this.authenticate(authState.token || '');

				this.startPingTimer();
				this.startLogFlushTimer();
			};

			this.socket.onclose = (event) => {
				console.log('[WS] Disconnected:', event.code, event.reason);
				// Ignore close events from superseded sockets
				if (this.socket !== socket) return;
				this.cleanup();
				this.state.connectionState = this.authRejected ? 'unauthorized' : 'disconnected';

				// Auto-reconnect unless explicitly disconnected
				this.scheduleReconnect();
			};

			this.socket.onerror = (error) => {
				console.error('[WS] Error:', error);
				this.state.error = 'WebSocket connection error';
			};

			this.socket.onmessage = (event) => {
				this.handleMessage(event.data);
			};
		} catch (error) {
			console.error('[WS] Failed to connect:', error);
			this.state.connectionState = 'disconnected';
			this.state.error = 'Failed to establish connection';
			this.scheduleReconnect();
		}
	}

	disconnect(): void {
		this.shouldReconnect = false;
		this.clearAuthRejection();
		this.recentRejections = [];
		if (this.socket) {
			this.socket.close(1000, 'Client disconnect');
			this.socket = null;
		}
		this.cleanup();
		this.state.connectionState = 'disconnected';
		this.subscriptions.clear();
		this.metricsSubscriptions.clear();
	}

	private cleanup(): void {
		if (this.pingTimer) {
			clearInterval(this.pingTimer);
			this.pingTimer = null;
		}
		if (this.reconnectTimer) {
			clearTimeout(this.reconnectTimer);
			this.reconnectTimer = null;
		}
		if (this.logFlushTimer) {
			clearInterval(this.logFlushTimer);
			this.logFlushTimer = null;
		}
		this.flushLogBuffer();
	}

	private startLogFlushTimer(): void {
		if (this.logFlushTimer) return;
		this.logFlushTimer = setInterval(() => {
			this.flushLogBuffer();
		}, WebSocketClient.LOG_FLUSH_INTERVAL_MS);
	}

	private flushLogBuffer(): void {
		if (this.logBuffer.size === 0) return;

		for (const [serverId, logs] of this.logBuffer) {
			if (logs.length > 0) {
				this.logEntryHandlers.forEach((handler) => handler(serverId, logs));
			}
		}
		this.logBuffer.clear();
	}

	private scheduleReconnect(): void {
		if (!this.shouldReconnect || this.authRejected || this.reconnectTimer) return;

		const delay = Math.min(
			this.reconnectDelay * Math.pow(2, this.reconnectAttempts),
			WebSocketClient.MAX_RECONNECT_DELAY_MS
		);
		this.reconnectAttempts++;

		console.log(`[WS] Reconnecting in ${delay}ms (attempt ${this.reconnectAttempts})`);
		this.reconnectTimer = setTimeout(() => {
			this.reconnectTimer = null;
			this.connect();
		}, delay);
	}

	private reconnectNow(): void {
		if (!this.shouldReconnect || this.authRejected) return;
		if (this.socket?.readyState === WebSocket.OPEN) return;
		if (this.reconnectTimer) {
			clearTimeout(this.reconnectTimer);
			this.reconnectTimer = null;
		}
		this.reconnectAttempts = 0;
		this.connect();
	}

	private startPingTimer(): void {
		this.pingTimer = setInterval(() => {
			this.sendPing();
		}, 30000);
	}

	private handleMessage(data: ArrayBuffer): void {
		try {
			const msg = fromBinary(WebSocketServerMessageSchema, new Uint8Array(data));

			this.messageHandlers.forEach((handler) => handler(msg));

			switch (msg.type) {
				case WSMessageType.WS_MESSAGE_TYPE_AUTH_OK:
					console.log('[WS] Authenticated');
					this.state.connectionState = 'authenticated';
					this.resubscribeAll();
					break;

				case WSMessageType.WS_MESSAGE_TYPE_AUTH_FAIL:
					console.error('[WS] Auth failed:', msg.payload.value);
					this.handleAuthRejected();
					break;

				case WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBED:
					if (msg.payload.case === 'subscribed') {
						console.log('[WS] Subscribed to:', msg.payload.value.serverId);
					}
					break;

				case WSMessageType.WS_MESSAGE_TYPE_UNSUBSCRIBED:
					if (msg.payload.case === 'unsubscribed') {
						console.log('[WS] Unsubscribed from:', msg.payload.value.serverId);
					}
					break;

				case WSMessageType.WS_MESSAGE_TYPE_LOGS:
					if (msg.payload.case === 'logs') {
						const logsMsg = msg.payload.value as LogsMessage;
						this.logHandlers.forEach((handler) => handler(logsMsg.serverId, logsMsg.logs));
					}
					break;

				case WSMessageType.WS_MESSAGE_TYPE_LOG:
					if (msg.payload.case === 'log') {
						const logMsg = msg.payload.value as LogMessage;
						if (logMsg.log) {
							// Buffer log entries for batched dispatch
							const buffer = this.logBuffer.get(logMsg.serverId) || [];
							buffer.push(logMsg.log);
							this.logBuffer.set(logMsg.serverId, buffer);
						}
					}
					break;

				case WSMessageType.WS_MESSAGE_TYPE_COMMAND_RESULT:
					if (msg.payload.case === 'commandResult') {
						const result = msg.payload.value as CommandResultMessage;
						this.commandResultHandlers.forEach((handler) => handler(result));
					}
					break;

				case WSMessageType.WS_MESSAGE_TYPE_COMMAND_COMPLETIONS_RESULT:
					if (msg.payload.case === 'commandCompletionsResult') {
						const result = msg.payload.value as CommandCompletionsResultMessage;
						this.commandCompletionsResultHandlers.forEach((handler) => handler(result));
					}
					break;

				case WSMessageType.WS_MESSAGE_TYPE_METRICS:
					if (msg.payload.case === 'metrics') {
						const metricsMsg = msg.payload.value as MetricsMessage;
						if (metricsMsg.sample) {
							this.metricsHandlers.forEach((handler) =>
								handler(metricsMsg.serverId, metricsMsg.sample!)
							);
						}
					}
					break;

				case WSMessageType.WS_MESSAGE_TYPE_ERROR:
					if (msg.payload.case === 'error') {
						console.error('[WS] Server error:', msg.payload.value.error);
						this.state.error = msg.payload.value.error;
					}
					break;

				case WSMessageType.WS_MESSAGE_TYPE_PONG:
					break;
			}
		} catch (error) {
			console.error('[WS] Failed to parse message:', error);
		}
	}

	private send(data: Uint8Array<ArrayBuffer>): boolean {
		if (this.socket?.readyState !== WebSocket.OPEN) {
			console.warn('[WS] Cannot send, socket not open');
			return false;
		}
		this.socket.send(data);
		return true;
	}

	// Re-authenticates the socket with the current token
	reauthenticate(): void {
		const wasRejected = this.authRejected;
		this.clearAuthRejection();
		this.state.error = null;
		if (this.socket?.readyState === WebSocket.OPEN) {
			if (wasRejected) this.state.connectionState = 'connected';
			const authState = get(authStore);
			this.authenticate(authState.token || '');
		} else {
			// Reconnect socket after auth rejection
			this.reconnectNow();
		}
	}

	// Pause reconnects and validate the current session
	private handleAuthRejected(): void {
		this.state.connectionState = 'unauthorized';
		this.state.error = 'Signed out, sign in again to resume live updates';
		if (this.authRejected) return;
		this.authRejected = true;
		const now = Date.now();
		this.recentRejections = this.recentRejections.filter(
			(t) => now - t < WebSocketClient.AUTH_RETRY_MAX_MS
		);
		this.recentRejections.push(now);
		// RPC interceptor logs out revoked sessions automatically
		authStore.validateSession().then((valid) => {
			if (!this.authRejected) return;
			// Stay disconnected after sign out
			if (!get(authStore).token) return;
			if (valid && this.recentRejections.length === 1) {
				this.reauthenticate();
				return;
			}
			const delay = Math.min(
				WebSocketClient.AUTH_RETRY_BASE_MS * 2 ** (this.recentRejections.length - 1),
				WebSocketClient.AUTH_RETRY_MAX_MS
			);
			this.authRetryTimer = setTimeout(() => {
				this.authRetryTimer = null;
				if (this.authRejected) this.reauthenticate();
			}, delay);
		});
	}

	private clearAuthRejection(): void {
		this.authRejected = false;
		if (this.authRetryTimer) {
			clearTimeout(this.authRetryTimer);
			this.authRetryTimer = null;
		}
	}

	private authenticate(token: string): void {
		const msg = create(WebSocketClientMessageSchema, {
			type: WSMessageType.WS_MESSAGE_TYPE_AUTH,
			payload: {
				case: 'auth',
				value: create(AuthMessageSchema, { token })
			}
		});
		this.send(toBinary(WebSocketClientMessageSchema, msg));
	}

	subscribe(serverId: string, tail: number = 500): void {
		this.subscriptions.set(serverId, tail);

		if (this.state.connectionState !== 'authenticated') {
			return;
		}

		const msg = create(WebSocketClientMessageSchema, {
			type: WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBE,
			payload: {
				case: 'subscribe',
				value: create(SubscribeMessageSchema, { serverId, tail })
			}
		});
		this.send(toBinary(WebSocketClientMessageSchema, msg));
	}

	unsubscribe(serverId: string): void {
		this.subscriptions.delete(serverId);

		if (this.state.connectionState !== 'authenticated') {
			return;
		}

		const msg = create(WebSocketClientMessageSchema, {
			type: WSMessageType.WS_MESSAGE_TYPE_UNSUBSCRIBE,
			payload: {
				case: 'unsubscribe',
				value: create(UnsubscribeMessageSchema, { serverId })
			}
		});
		this.send(toBinary(WebSocketClientMessageSchema, msg));
	}

	subscribeMetrics(serverId: string): void {
		const count = this.metricsSubscriptions.get(serverId) || 0;
		this.metricsSubscriptions.set(serverId, count + 1);

		this.connect();

		if (count > 0 || this.state.connectionState !== 'authenticated') {
			return;
		}

		const msg = create(WebSocketClientMessageSchema, {
			type: WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBE,
			payload: {
				case: 'subscribe',
				value: create(SubscribeMessageSchema, { serverId, metrics: true })
			}
		});
		this.send(toBinary(WebSocketClientMessageSchema, msg));
	}

	unsubscribeMetrics(serverId: string): void {
		const count = this.metricsSubscriptions.get(serverId) || 0;
		if (count > 1) {
			this.metricsSubscriptions.set(serverId, count - 1);
			return;
		}
		this.metricsSubscriptions.delete(serverId);

		if (this.state.connectionState !== 'authenticated') {
			return;
		}

		const msg = create(WebSocketClientMessageSchema, {
			type: WSMessageType.WS_MESSAGE_TYPE_UNSUBSCRIBE,
			payload: {
				case: 'unsubscribe',
				value: create(UnsubscribeMessageSchema, { serverId, metrics: true })
			}
		});
		this.send(toBinary(WebSocketClientMessageSchema, msg));
	}

	// Returns false when unauthenticated so callers fall back
	sendCommand(serverId: string, command: string): boolean {
		if (this.state.connectionState !== 'authenticated') {
			return false;
		}

		const msg = create(WebSocketClientMessageSchema, {
			type: WSMessageType.WS_MESSAGE_TYPE_COMMAND,
			payload: {
				case: 'command',
				value: create(CommandMessageSchema, { serverId, command })
			}
		});
		return this.send(toBinary(WebSocketClientMessageSchema, msg));
	}

	sendCommandCompletions(serverId: string, command: string, cursor?: number): boolean {
		if (this.state.connectionState !== 'authenticated') {
			return false;
		}

		const msg = create(WebSocketClientMessageSchema, {
			type: WSMessageType.WS_MESSAGE_TYPE_COMMAND_COMPLETIONS,
			payload: {
				case: 'commandCompletions',
				value: create(CommandCompletionsMessageSchema, {
					serverId,
					command,
					...(cursor !== undefined ? { cursor } : {})
				})
			}
		});
		return this.send(toBinary(WebSocketClientMessageSchema, msg));
	}

	private sendPing(): void {
		if (
			this.state.connectionState !== 'authenticated' &&
			this.state.connectionState !== 'connected'
		) {
			return;
		}

		const msg = create(WebSocketClientMessageSchema, {
			type: WSMessageType.WS_MESSAGE_TYPE_PING,
			payload: { case: undefined, value: undefined }
		});
		this.send(toBinary(WebSocketClientMessageSchema, msg));
	}

	private resubscribeAll(): void {
		for (const [serverId, tail] of this.subscriptions) {
			const msg = create(WebSocketClientMessageSchema, {
				type: WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBE,
				payload: {
					case: 'subscribe',
					value: create(SubscribeMessageSchema, { serverId, tail })
				}
			});
			this.send(toBinary(WebSocketClientMessageSchema, msg));
		}
		for (const serverId of this.metricsSubscriptions.keys()) {
			const msg = create(WebSocketClientMessageSchema, {
				type: WSMessageType.WS_MESSAGE_TYPE_SUBSCRIBE,
				payload: {
					case: 'subscribe',
					value: create(SubscribeMessageSchema, { serverId, metrics: true })
				}
			});
			this.send(toBinary(WebSocketClientMessageSchema, msg));
		}
	}

	onMessage(handler: MessageHandler): () => void {
		this.messageHandlers.add(handler);
		return () => this.messageHandlers.delete(handler);
	}

	onLogs(handler: LogHandler): () => void {
		this.logHandlers.add(handler);
		return () => this.logHandlers.delete(handler);
	}

	onLogEntry(handler: LogEntryHandler): () => void {
		this.logEntryHandlers.add(handler);
		return () => this.logEntryHandlers.delete(handler);
	}

	onCommandResult(handler: CommandResultHandler): () => void {
		this.commandResultHandlers.add(handler);
		return () => this.commandResultHandlers.delete(handler);
	}

	onCommandCompletionsResult(handler: CommandCompletionsResultHandler): () => void {
		this.commandCompletionsResultHandlers.add(handler);
		return () => this.commandCompletionsResultHandlers.delete(handler);
	}

	onMetrics(handler: MetricsHandler): () => void {
		this.metricsHandlers.add(handler);
		return () => this.metricsHandlers.delete(handler);
	}

	get isReady(): boolean {
		return this.state.connectionState === 'authenticated';
	}
}

export const wsClient = new WebSocketClient();
