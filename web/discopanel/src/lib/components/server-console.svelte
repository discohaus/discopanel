<script lang="ts">
	import { onDestroy, untrack } from 'svelte';
	import { page } from '$app/state';
	import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
	import { create } from '@bufbuild/protobuf';
	import { timestampDate } from '@bufbuild/protobuf/wkt';
	import type { Server, ServerAction } from '$lib/proto/discopanel/v1/storage_pb';
	import { ServerStatus, ServerActionKindSchema } from '$lib/proto/discopanel/v1/storage_pb';
	import { enumLabel } from '$lib/proto-meta';
	import type { LogEntry, CommandToken } from '$lib/proto/discopanel/v1/server_pb';
	import {
		GetServerLogsRequestSchema,
		ClearServerLogsRequestSchema,
		SendCommandRequestSchema,
		UploadToMCLogsRequestSchema,
		GetCommandCompletionsRequestSchema,
		IsCommandCompletionAvailableRequestSchema
	} from '$lib/proto/discopanel/v1/server_pb';
	import CommandCompletionOverlay from './command-completion-overlay.svelte';
	import { Button } from '$lib/components/ui/button';
	import { notify } from '$lib/stores/activity.svelte';
	import {
		Send,
		Loader2,
		Download,
		Share,
		Trash2,
		ArrowDown,
		ChevronDown,
		Activity,
		Terminal,
		ChevronRight,
		X,
		Sparkles
	} from '@lucide/svelte';
	import * as Tooltip from '$lib/components/ui/tooltip/index.js';
	import { mode } from 'mode-watcher';
	import { parseMinecraftColors, themedAnsiConverter } from '$lib/ansi-console';
	import { statusMeta, isUp, TONE_BG } from '$lib/server-status';
	import { wsClient } from '$lib/stores/websocket.svelte';
	import { registerRefresh } from '$lib/stores/refresh';
	import { copyToClipboard } from '$lib/utils/clipboard';
	import { ConfirmDialog } from '$lib/components/app';

	let ansiConverter = $derived(themedAnsiConverter(mode.current));

	let { server, active = false }: { server: Server; active?: boolean } = $props();

	let logEntries = $state<LogEntry[]>([]);
	let command = $state('');
	let loading = $state(false);
	let commandInFlight = $state(false);
	let commandTimeout: ReturnType<typeof setTimeout> | null = null;
	let autoScroll = $state(true);
	let unseenLines = $state(0);
	let scrollAreaRef = $state<HTMLDivElement | null>(null);
	let inputRef = $state<HTMLInputElement | null>(null);
	let tailLines = $state(500);
	const MAX_LOG_ENTRIES = 5000;
	const TAIL_OPTIONS = [100, 500, 1000, 2000];

	// Actions channel shows DiscoPanel server events
	let channel = $state<'server' | 'actions'>('server');
	const CHANNELS = [
		{ id: 'server', label: 'server', icon: Terminal },
		{ id: 'actions', label: 'activity', icon: Activity }
	] as const;
	let actions = $state<ServerAction[]>([]);
	let actionsLoaded = $state(false);
	let highlightMs = $state(0);
	let sourceFilter = $state('all');
	let expandedId = $state<bigint | null>(null);

	// Style automated actions differently from user actions
	const AUTOMATION_SOURCES = new Set([
		'panel',
		'runtime',
		'crash doctor',
		'scheduler',
		'provisioner',
		'mod check',
		'autopause',
		'autostop',
		'autostart',
		'wake-on-connect'
	]);

	let actionSources = $derived([...new Set(actions.map((a) => a.source).filter(Boolean))].sort());
	let traceFilter = $state('');
	let visibleActions = $derived(
		actions.filter(
			(a) =>
				(sourceFilter === 'all' || a.source === sourceFilter) &&
				(traceFilter === '' || a.traceId === traceFilter)
		)
	);

	function toggleExpanded(a: ServerAction) {
		expandedId = expandedId === a.id ? null : a.id;
	}

	function actionDetails(a: ServerAction): [string, string][] {
		const rows: [string, string][] = [];
		if (a.kind) rows.push(['action', enumLabel(ServerActionKindSchema, a.kind)]);
		for (const key of Object.keys(a.attrs).sort()) rows.push([key, a.attrs[key]]);
		if (a.traceId) rows.push(['trace', a.traceId]);
		return rows;
	}

	// Re-pin scroll to newest line when switching channels
	function switchChannel(next: 'server' | 'actions') {
		if (channel === next) return;
		channel = next;
		autoScroll = true;
		unseenLines = 0;
		expandedId = null;
	}

	// Read channel and highlight params from URL
	$effect(() => {
		const ch = page.url.searchParams.get('channel');
		const hl = page.url.searchParams.get('hl');
		untrack(() => {
			if (ch === 'actions') channel = 'actions';
			highlightMs = hl ? Number(hl) : 0;
		});
	});

	$effect(() => {
		if (!active || channel !== 'actions') return;
		untrack(() => loadActions(true));
		const timer = setInterval(() => loadActions(false), 5000);
		return () => clearInterval(timer);
	});

	async function loadActions(initial: boolean) {
		try {
			const last = actions.length > 0 ? actions[actions.length - 1].id : 0n;
			const res = await rpcClient.server.getServerActions(
				{
					id: server.id,
					afterId: initial ? 0n : last
				},
				silentCallOptions
			);
			if (initial) {
				// Unpin auto-scroll when jumping to a highlighted event
				if (highlightMs > 0) autoScroll = false;
				actions = res.actions;
			} else if (res.actions.length > 0) {
				actions = [...actions, ...res.actions];
			}
			actionsLoaded = true;
			if (initial) queueMicrotask(scrollToActionAnchor);
		} catch {
			// Ignore background action poll errors
		}
	}

	function actionHighlighted(a: ServerAction) {
		if (highlightMs <= 0 || !a.timestamp) return false;
		return timestampDate(a.timestamp).getTime() >= highlightMs;
	}

	// Scroll to highlighted action or latest entry
	function scrollToActionAnchor() {
		if (!scrollAreaRef) return;
		const target = scrollAreaRef.querySelector('.action-highlight');
		if (target) {
			target.scrollIntoView({ block: 'center' });
		} else {
			autoScroll = true;
			scrollAreaRef.scrollTop = scrollAreaRef.scrollHeight;
		}
	}

	function actionTime(a: ServerAction) {
		if (!a.timestamp) return '';
		return timestampDate(a.timestamp).toLocaleString(undefined, {
			month: 'short',
			day: 'numeric',
			hour: '2-digit',
			minute: '2-digit',
			second: '2-digit'
		});
	}

	// Command history for arrow-key navigation
	let history: string[] = [];
	let historyIndex = $state(-1);
	let draftCommand = '';

	let wsConnectionState = $derived(wsClient.state.connectionState);
	let meta = $derived(statusMeta(server.status));
	let canSend = $derived(isUp(server.status));

	let cleanupHandlers: (() => void)[] = [];
	let previousServerId = server.id;

	onDestroy(() => {
		untrack(() => cleanupWebSocket());
		clearCompletions();
		if (commandTimeout) clearTimeout(commandTimeout);
	});

	// Subscribe to WebSocket while console tab is active
	$effect(() => {
		if (active) {
			untrack(() => setupWebSocket());
		} else {
			untrack(() => cleanupWebSocket());
		}
	});

	$effect(() => {
		if (!active) return;
		return registerRefresh(() => fetchLogs());
	});

	// Poll logs via RPC when WebSocket is disconnected
	const FALLBACK_POLL_MS = 3000;
	$effect(() => {
		if (!active || streamLive || !canSend) return;
		untrack(() => fetchLogs(true));
		const timer = setInterval(() => {
			if (document.visibilityState === 'visible') fetchLogs(true);
		}, FALLBACK_POLL_MS);
		return () => clearInterval(timer);
	});

	// Swap subscriptions when viewing a different server
	$effect(() => {
		const currentServerId = server.id;
		if (currentServerId !== previousServerId) {
			const oldServerId = previousServerId;
			previousServerId = currentServerId;

			untrack(() => {
				wsClient.unsubscribe(oldServerId);
				logEntries = [];
				actions = [];
				actionsLoaded = false;
				sourceFilter = 'all';
				expandedId = null;
				command = '';
				clearCompletions();
				unseenLines = 0;

				if (active) {
					wsClient.subscribe(currentServerId, tailLines);
					if (channel === 'actions') loadActions(true);
				}
			});
		}
	});

	function setupWebSocket() {
		cleanupWebSocket();
		wsClient.connect();

		const unsubLogs = wsClient.onLogs((serverId, logs) => {
			if (serverId === server.id) {
				logEntries = logs.length > MAX_LOG_ENTRIES ? logs.slice(-MAX_LOG_ENTRIES) : logs;
			}
		});

		const unsubLogEntry = wsClient.onLogEntry((serverId, logs) => {
			if (serverId === server.id && logs.length > 0) {
				const combined = [...logEntries, ...logs];
				logEntries =
					combined.length > MAX_LOG_ENTRIES ? combined.slice(-MAX_LOG_ENTRIES) : combined;
				if (!autoScroll) unseenLines += logs.length;
			}
		});

		const unsubCommandResult = wsClient.onCommandResult((result) => {
			if (result.serverId === server.id) {
				clearCommandInFlight();
				if (!result.success) {
					notify.error(result.error || 'Failed to execute command');
				}
			}
		});

		const unsubCommandCompletionsResult = wsClient.onCommandCompletionsResult((result) => {
			if (result.serverId === server.id) {
				handleCompletionResult(
					result.command,
					result.cursor,
					result.tokens,
					result.replaceStart,
					result.replaceEnd,
					result.usageHints
				);
			}
		});

		cleanupHandlers = [unsubLogs, unsubLogEntry, unsubCommandResult, unsubCommandCompletionsResult];
		wsClient.subscribe(server.id, tailLines);
	}

	function cleanupWebSocket() {
		wsClient.unsubscribe(server.id);
		cleanupHandlers.forEach((cleanup) => cleanup());
		cleanupHandlers = [];
	}

	// Keep scroll pinned to bottom of active channel
	$effect(() => {
		const count = channel === 'actions' ? visibleActions.length : logEntries.length;
		if (count > 0 && autoScroll && scrollAreaRef) {
			queueMicrotask(() => {
				if (scrollAreaRef) {
					scrollAreaRef.scrollTop = scrollAreaRef.scrollHeight;
				}
			});
		}
	});

	function handleScroll() {
		if (!scrollAreaRef) return;

		const { scrollTop, scrollHeight, clientHeight } = scrollAreaRef;
		const isAtBottom = scrollHeight - scrollTop - clientHeight < 5;

		if (isAtBottom && !autoScroll) {
			autoScroll = true;
			unseenLines = 0;
		} else if (!isAtBottom && autoScroll) {
			autoScroll = false;
		}
	}

	function jumpToBottom() {
		if (!scrollAreaRef) return;
		scrollAreaRef.scrollTop = scrollAreaRef.scrollHeight;
		autoScroll = true;
		unseenLines = 0;
	}

	let polling = false;

	async function fetchLogs(background = false) {
		if (loading || commandInFlight) return;
		if (background && polling) return;
		if (server.status === ServerStatus.STOPPED) return;

		if (background) polling = true;
		else loading = true;
		const requestedId = server.id;
		try {
			const request = create(GetServerLogsRequestSchema, {
				id: requestedId,
				tail: tailLines
			});
			// Suppress loading state and errors during background polls
			const response = await rpcClient.server.getServerLogs(
				request,
				background ? silentCallOptions : undefined
			);
			// Ignore stale responses after server switch or reconnect
			if (requestedId !== server.id || (background && streamLive)) return;
			const logs = response.logs || [];
			logEntries = logs.length > MAX_LOG_ENTRIES ? logs.slice(-MAX_LOG_ENTRIES) : logs;
		} catch (error) {
			if (!background) console.error('Failed to fetch logs:', error);
		} finally {
			if (background) polling = false;
			else loading = false;
		}
	}

	function clearCommandInFlight() {
		if (commandTimeout) {
			clearTimeout(commandTimeout);
			commandTimeout = null;
		}
		commandInFlight = false;
	}

	let isNavigatingHistory = false;

	function navigateHistory(direction: -1 | 1) {
		if (history.length === 0) return;
		isNavigatingHistory = true;
		clearCompletions();
		if (historyIndex === -1) {
			if (direction === 1) return;
			draftCommand = command;
			historyIndex = history.length - 1;
		} else {
			const next = historyIndex + direction;
			if (next >= history.length) {
				historyIndex = -1;
				command = draftCommand;
				isNavigatingHistory = false;
				return;
			}
			historyIndex = Math.max(next, 0);
		}
		command = history[historyIndex] ?? '';
	}

	let completionSupported = $state(false);

	$effect(() => {
		const serverId = server.id;
		const serverUp = canSend;
		if (!serverId) {
			completionSupported = false;
			return;
		}
		void serverUp;
		const req = create(IsCommandCompletionAvailableRequestSchema, { id: serverId });
		rpcClient.server
			.isCommandCompletionAvailable(req, silentCallOptions)
			.then((res) => {
				completionSupported = res.available;
			})
			.catch(() => {
				completionSupported = false;
			});
	});

	let completionTokens = $state<CommandToken[]>([]);
	let completionUsageHints = $state<string[]>([]);
	let completionReplaceStart = $state(0);
	let completionReplaceEnd = $state(0);
	let selectedTokenIndex = $state(0);
	let showCompletions = $state(false);
	let completionEnabled = $state(
		typeof window !== 'undefined'
			? localStorage.getItem('discopanel_completion_enabled') !== 'false'
			: true
	);
	let completionDebounceTimer: ReturnType<typeof setTimeout> | null = null;
	let completionFallbackTimer: ReturnType<typeof setTimeout> | null = null;
	let completionGeneration = 0;
	// Command and cursor position the open or in-flight suggestions belong to
	let pendingCompletionCmd: string | null = null;
	let pendingCompletionCursor = 0;
	let completionAnswered = false;
	let suppressAutoComplete = false;

	function currentCursor(): number {
		return inputRef?.selectionStart ?? command.length;
	}

	function toggleCompletion() {
		completionEnabled = !completionEnabled;
		if (typeof window !== 'undefined') {
			localStorage.setItem('discopanel_completion_enabled', String(completionEnabled));
		}
		if (!completionEnabled) {
			clearCompletions();
		}
	}

	function clearCompletions() {
		completionGeneration++;
		if (completionDebounceTimer) clearTimeout(completionDebounceTimer);
		if (completionFallbackTimer) clearTimeout(completionFallbackTimer);
		completionDebounceTimer = null;
		completionFallbackTimer = null;
		pendingCompletionCmd = null;
		pendingCompletionCursor = 0;
		completionTokens = [];
		completionUsageHints = [];
		completionReplaceStart = 0;
		completionReplaceEnd = 0;
		showCompletions = false;
	}

	$effect(() => {
		const currentCmd = command;
		if (
			!completionSupported ||
			!completionEnabled ||
			!canSend ||
			isNavigatingHistory ||
			!currentCmd.trim()
		) {
			clearCompletions();
			return;
		}
		if (suppressAutoComplete) {
			suppressAutoComplete = false;
			return;
		}
		untrack(() => scheduleCompletions(currentCmd, currentCursor()));
	});

	// Applies suggestions only when they answer the current input & cursor
	function handleCompletionResult(
		cmd: string,
		cursor: number | undefined,
		tokens: CommandToken[],
		replaceStart: number,
		replaceEnd: number,
		usageHints: string[]
	) {
		if (pendingCompletionCmd === null || cmd !== pendingCompletionCmd || completionAnswered) return;
		if (cursor !== undefined && cursor !== pendingCompletionCursor) return;
		completionAnswered = true;
		if (completionFallbackTimer) clearTimeout(completionFallbackTimer);
		completionFallbackTimer = null;
		completionTokens = tokens;
		completionUsageHints = usageHints;
		completionReplaceStart = replaceStart;
		completionReplaceEnd = replaceEnd;
		selectedTokenIndex = 0;
		showCompletions = tokens.length > 0 || usageHints.length > 0;
	}

	function scheduleCompletions(cmd: string, cursor: number, immediate = false) {
		if (completionDebounceTimer) clearTimeout(completionDebounceTimer);
		if (completionFallbackTimer) clearTimeout(completionFallbackTimer);
		const generation = ++completionGeneration;
		const clampedCursor = Math.max(0, Math.min(cursor, cmd.length));
		pendingCompletionCmd = cmd;
		pendingCompletionCursor = clampedCursor;
		completionAnswered = false;
		if (immediate) {
			fetchCompletions(cmd, clampedCursor, generation);
			return;
		}
		completionDebounceTimer = setTimeout(() => {
			completionDebounceTimer = null;
			fetchCompletions(cmd, clampedCursor, generation);
		}, 60);
	}

	function fetchCompletions(cmd: string, cursor: number, generation: number) {
		if (
			generation !== completionGeneration ||
			pendingCompletionCmd !== cmd ||
			pendingCompletionCursor !== cursor
		) {
			return;
		}
		if (!wsClient.sendCommandCompletions(server.id, cmd, cursor)) {
			void fetchCompletionsViaRpc(cmd, cursor, generation);
			return;
		}
		// Fall back to RPC if WebSocket times out
		completionFallbackTimer = setTimeout(() => {
			completionFallbackTimer = null;
			if (generation === completionGeneration && !completionAnswered) {
				void fetchCompletionsViaRpc(cmd, cursor, generation);
			}
		}, 500);
	}

	async function fetchCompletionsViaRpc(cmd: string, cursor: number, generation: number) {
		try {
			const req = create(GetCommandCompletionsRequestSchema, {
				id: server.id,
				command: cmd,
				cursor
			});
			const res = await rpcClient.server.getCommandCompletions(req, silentCallOptions);
			if (generation !== completionGeneration) return;
			handleCompletionResult(
				cmd,
				cursor,
				res.tokens,
				res.replaceStart,
				res.replaceEnd,
				res.usageHints
			);
		} catch {
			if (generation === completionGeneration && pendingCompletionCmd === cmd) clearCompletions();
		}
	}

	// Tracks unclosed [...] or {...} outside quotes (selectors / item components / NBT)
	function hasUnclosedDelimiter(text: string): boolean {
		let brackets = 0;
		let braces = 0;
		let quote: string | null = null;
		let escaped = false;
		for (let i = 0; i < text.length; i++) {
			const ch = text[i];
			if (escaped) {
				escaped = false;
				continue;
			}
			if (quote) {
				if (ch === '\\') escaped = true;
				else if (ch === quote) quote = null;
				continue;
			}
			if (ch === '"' || ch === "'") quote = ch;
			else if (ch === '[') brackets++;
			else if (ch === ']' && brackets > 0) brackets--;
			else if (ch === '{') braces++;
			else if (ch === '}' && braces > 0) braces--;
		}
		return brackets > 0 || braces > 0;
	}

	function selectCompletion(token: CommandToken) {
		const start = Math.max(0, Math.min(completionReplaceStart, command.length));
		const end = Math.max(start, Math.min(completionReplaceEnd, command.length));
		const before = command.slice(0, start);
		const after = command.slice(end);
		const inserted = token.text;

		const nextBeforeSpace = before + inserted;
		const insideUnclosed = hasUnclosedDelimiter(nextBeforeSpace);
		const endsWithContinuation = /[[{=,:!#/]$/.test(inserted);
		const alreadyHasSpace = after.startsWith(' ');
		const suffix = !insideUnclosed && !endsWithContinuation && !alreadyHasSpace ? ' ' : '';

		const nextCommand = nextBeforeSpace + suffix + after;
		const nextCursor = nextBeforeSpace.length + suffix.length;

		clearCompletions();
		isNavigatingHistory = false;
		suppressAutoComplete = true;
		command = nextCommand;

		queueMicrotask(() => {
			if (inputRef) {
				inputRef.focus();
				inputRef.setSelectionRange(nextCursor, nextCursor);
			}
			if (completionSupported && completionEnabled && canSend) {
				scheduleCompletions(nextCommand, nextCursor, true);
			}
		});
	}

	function handleCursorMove() {
		if (!completionSupported || !completionEnabled || !canSend || isNavigatingHistory) return;
		if (!command.trim()) return;
		const pos = currentCursor();
		if (command === pendingCompletionCmd && pos === pendingCompletionCursor) return;
		scheduleCompletions(command, pos);
	}

	function handleInputKeydown(e: KeyboardEvent) {
		if (['ArrowUp', 'ArrowDown', 'Tab', 'Enter', 'Escape'].indexOf(e.key) === -1) {
			isNavigatingHistory = false;
		}

		if (isNavigatingHistory) {
			if (e.key === 'ArrowUp') {
				e.preventDefault();
				navigateHistory(-1);
				return;
			} else if (e.key === 'ArrowDown') {
				e.preventDefault();
				navigateHistory(1);
				return;
			}
		}

		if (showCompletions) {
			if (completionTokens.length > 0) {
				if (e.key === 'ArrowDown') {
					e.preventDefault();
					selectedTokenIndex = (selectedTokenIndex + 1) % completionTokens.length;
					return;
				} else if (e.key === 'ArrowUp') {
					e.preventDefault();
					selectedTokenIndex =
						(selectedTokenIndex - 1 + completionTokens.length) % completionTokens.length;
					return;
				} else if (e.key === 'Tab') {
					e.preventDefault();
					selectCompletion(completionTokens[selectedTokenIndex]);
					return;
				}
			} else if (e.key === 'Tab') {
				// Usage hints are informational only and must not be inserted on Tab
				e.preventDefault();
				return;
			}
			if (e.key === 'Escape') {
				e.preventDefault();
				clearCompletions();
				return;
			}
		} else if (e.key === 'Tab' && completionSupported && completionEnabled && canSend) {
			e.preventDefault();
			scheduleCompletions(command, currentCursor(), true);
			return;
		}

		if (e.key === 'Enter') {
			clearCompletions();
			isNavigatingHistory = false;
			sendCommand();
		} else if (e.key === 'ArrowUp') {
			e.preventDefault();
			navigateHistory(-1);
		} else if (e.key === 'ArrowDown') {
			e.preventDefault();
			navigateHistory(1);
		}
	}

	async function sendCommand() {
		if (!command.trim() || !canSend) return;

		commandInFlight = true;
		if (commandTimeout) clearTimeout(commandTimeout);
		// Reset sending state if WebSocket drops mid-command
		commandTimeout = setTimeout(() => clearCommandInFlight(), 10000);
		const cmdToSend = command;
		command = '';
		if (history[history.length - 1] !== cmdToSend) {
			history.push(cmdToSend);
			if (history.length > 100) history.shift();
		}
		historyIndex = -1;
		draftCommand = '';

		// Send via WebSocket or fall back to RPC
		if (wsClient.isReady && wsClient.sendCommand(server.id, cmdToSend)) {
			return;
		}
		try {
			const request = create(SendCommandRequestSchema, {
				id: server.id,
				command: cmdToSend
			});
			const response = await rpcClient.server.sendCommand(request, silentCallOptions);
			if (!response.success) {
				notify.error(response.error || 'Failed to execute command');
			}
		} catch (error) {
			notify.error(
				'Failed to send command: ' + (error instanceof Error ? error.message : 'Unknown error')
			);
			// Restore unsent command on failure
			if (!command) command = cmdToSend;
		} finally {
			clearCommandInFlight();
		}
		if (!streamLive) fetchLogs(true);
	}

	let clearConfirmOpen = $state(false);

	async function clearLogs() {
		try {
			const request = create(ClearServerLogsRequestSchema, {
				id: server.id
			});
			await rpcClient.server.clearServerLogs(request, silentCallOptions);
			logEntries = [];
			unseenLines = 0;
			notify.success('Console cleared');
		} catch (error) {
			notify.error(
				'Failed to clear console: ' + (error instanceof Error ? error.message : 'Unknown error')
			);
		}
	}

	let uploading = $state(false);

	async function uploadToMCLogs() {
		if (uploading) return;
		uploading = true;
		let url = '';
		try {
			const request = create(UploadToMCLogsRequestSchema, { id: server.id });
			const response = await rpcClient.server.uploadToMCLogs(request, silentCallOptions);
			url = response.url;
		} catch (error) {
			notify.error(
				'Failed to upload to mclo.gs: ' + (error instanceof Error ? error.message : 'Unknown error')
			);
		} finally {
			uploading = false;
		}
		if (!url) return;
		// Show uploaded link even if clipboard copy fails
		const copied = await copyToClipboard(url);
		notify.success(copied ? 'mclo.gs link copied' : 'Logs uploaded, copy this link', {
			description: url,
			duration: 15000
		});
	}

	function downloadLogs() {
		const logText = logEntries.map((entry) => entry.message).join('\n');
		const blob = new Blob([logText], { type: 'text/plain' });
		const url = URL.createObjectURL(blob);
		const a = document.createElement('a');
		a.href = url;
		a.download = `${server.name}-logs-${new Date().toISOString()}.txt`;
		document.body.appendChild(a);
		a.click();
		document.body.removeChild(a);
		URL.revokeObjectURL(url);
		notify.success('Logs downloaded');
	}

	function handleTailChange() {
		// Resubscribe WebSocket with updated tail line count
		if (wsClient.isReady) {
			wsClient.unsubscribe(server.id);
			wsClient.subscribe(server.id, tailLines);
		} else {
			fetchLogs();
		}
	}

	let streamLive = $derived(wsConnectionState === 'authenticated');
	let streamLabel = $derived(
		wsConnectionState === 'authenticated'
			? 'Live stream connected'
			: wsConnectionState === 'connecting'
				? 'Connecting to stream...'
				: wsConnectionState === 'connected'
					? 'Authenticating stream...'
					: wsConnectionState === 'unauthorized'
						? 'Signed out, sign in again for live logs'
						: 'Stream offline, refreshing every few seconds'
	);
</script>

<div
	class="flex min-h-0 flex-1 flex-col overflow-hidden rounded-xl border bg-terminal shadow-sm transition-colors duration-300"
>
	<div
		class="flex shrink-0 flex-col border-b border-terminal-foreground/8 bg-terminal-foreground/4 transition-colors duration-300 sm:h-9.5 sm:flex-row sm:items-stretch sm:gap-3 sm:pr-2 sm:pl-3"
	>
		<!-- Separate toolbar row on mobile -->
		<div class="flex h-9.5 min-w-0 items-center gap-2 px-3 sm:contents">
			<div class="flex min-w-0 items-center gap-2 sm:py-2">
				<span class="relative flex size-2 shrink-0">
					{#if meta.transitional}
						<span
							class="absolute inline-flex h-full w-full animate-ping rounded-full opacity-60 {TONE_BG[
								meta.tone
							]}"
						></span>
					{/if}
					<span class="relative inline-flex size-2 rounded-full {TONE_BG[meta.tone]}"></span>
				</span>
				<span
					class="truncate font-mono text-xs font-medium tracking-wide text-terminal-foreground/85"
				>
					{server.name}
				</span>
				<span class="shrink-0 font-mono text-xs text-terminal-foreground/40"
					>{meta.label.toLowerCase()}</span
				>
			</div>

			<Tooltip.Root>
				<Tooltip.Trigger class="hidden self-center sm:inline-flex">
					<span
						class="inline-flex items-center gap-1.5 rounded-full border border-terminal-foreground/10 px-2 py-0.5 font-mono text-[10px] tracking-wide {streamLive
							? 'text-status-ok'
							: 'text-terminal-foreground/40'}"
					>
						<span
							class="size-1.5 rounded-full {streamLive
								? 'bg-status-ok'
								: 'bg-terminal-foreground/30'}"
							class:animate-pulse={streamLive}
						></span>
						{streamLive ? 'live' : wsConnectionState === 'unauthorized' ? 'signed out' : 'polling'}
					</span>
				</Tooltip.Trigger>
				<Tooltip.Content>{streamLabel}</Tooltip.Content>
			</Tooltip.Root>

			<div class="ml-auto flex min-w-0 shrink-0 items-center gap-2 sm:order-1 sm:py-1.5">
				{#if channel === 'actions'}
					{#if traceFilter}
						<button
							class="flex h-6 max-w-32 min-w-0 items-center gap-1 rounded-md border border-amber-600/40 px-2 font-mono text-[11px] text-amber-700/90 sm:max-w-none dark:border-amber-400/30 dark:text-amber-300/80"
							title="Clear incident filter"
							onclick={() => (traceFilter = '')}
						>
							<span class="truncate">{traceFilter}</span>
							<X class="size-3 shrink-0" />
						</button>
					{/if}
					<div
						class="flex h-6 items-center rounded-md border border-terminal-foreground/10 pl-2 font-mono text-[11px]"
						title="Filter by source"
					>
						<span class="hidden text-terminal-foreground/40 sm:inline">Source:</span>
						<span class="relative flex h-full items-center">
							<select
								bind:value={sourceFilter}
								class="h-full appearance-none bg-transparent pr-5 pl-1.5 font-mono text-[11px] text-terminal-foreground/70 focus:outline-none"
							>
								<option value="all" class="bg-terminal">all</option>
								{#each actionSources as source (source)}
									<option value={source} class="bg-terminal">{source}</option>
								{/each}
							</select>
							<ChevronDown
								class="pointer-events-none absolute right-1.5 size-3 text-terminal-foreground/40"
							/>
						</span>
					</div>
				{:else}
					<div
						class="flex h-6 items-center rounded-md border border-terminal-foreground/10 pl-2 font-mono text-[11px]"
						title="Lines loaded / lines of history to keep"
					>
						<span class="hidden text-terminal-foreground/40 sm:inline">Lines:</span>
						<span class="px-1.5 text-terminal-foreground/70 tabular-nums">{logEntries.length}</span>
						<span class="text-terminal-foreground/25">/</span>
						<span class="relative flex h-full items-center">
							<select
								bind:value={tailLines}
								onchange={handleTailChange}
								class="h-full appearance-none bg-transparent pr-5 pl-1.5 font-mono text-[11px] text-terminal-foreground/70 tabular-nums focus:outline-none"
							>
								{#each TAIL_OPTIONS as option (option)}
									<option value={option} class="bg-terminal">{option}</option>
								{/each}
							</select>
							<ChevronDown
								class="pointer-events-none absolute right-1.5 size-3 text-terminal-foreground/40"
							/>
						</span>
					</div>
					<div class="flex items-center gap-0.5 border-l border-terminal-foreground/10 pl-2">
						<Tooltip.Root>
							<Tooltip.Trigger>
								<Button
									size="icon"
									variant="ghost"
									onclick={uploadToMCLogs}
									disabled={uploading || logEntries.length === 0}
									class="size-6.5 text-terminal-foreground/45 hover:bg-terminal-foreground/10 hover:text-terminal-foreground"
								>
									{#if uploading}
										<Loader2 class="size-3.5 animate-spin" />
									{:else}
										<Share class="size-3.5" />
									{/if}
								</Button>
							</Tooltip.Trigger>
							<Tooltip.Content>Share via mclo.gs</Tooltip.Content>
						</Tooltip.Root>
						<Tooltip.Root>
							<Tooltip.Trigger>
								<Button
									size="icon"
									variant="ghost"
									onclick={downloadLogs}
									disabled={logEntries.length === 0}
									class="size-6.5 text-terminal-foreground/45 hover:bg-terminal-foreground/10 hover:text-terminal-foreground"
								>
									<Download class="size-3.5" />
								</Button>
							</Tooltip.Trigger>
							<Tooltip.Content>Download logs</Tooltip.Content>
						</Tooltip.Root>
						<Tooltip.Root>
							<Tooltip.Trigger>
								<Button
									size="icon"
									variant="ghost"
									onclick={() => (clearConfirmOpen = true)}
									disabled={logEntries.length === 0}
									aria-label="Clear console"
									class="size-6.5 text-terminal-foreground/45 hover:bg-terminal-foreground/10 hover:text-terminal-foreground"
								>
									<Trash2 class="size-3.5" />
								</Button>
							</Tooltip.Trigger>
							<Tooltip.Content>Clear console</Tooltip.Content>
						</Tooltip.Root>
					</div>
				{/if}
			</div>
		</div>

		<!-- Separate tab strip row on mobile -->
		<nav
			class="flex shrink-0 items-center gap-1 border-t border-terminal-foreground/8 px-3 py-1 sm:order-0 sm:items-end sm:border-t-0 sm:px-0 sm:pt-1.5"
			role="tablist"
			aria-label="Console channels"
		>
			{#each CHANNELS as tab (tab.id)}
				<button
					class="flex items-center gap-1.5 rounded-md border px-3 py-1 font-mono text-[11px] transition-colors sm:-mb-px sm:rounded-t-md sm:pt-1 sm:pb-1.5 {channel ===
					tab.id
						? 'border-terminal-foreground/10 bg-terminal text-terminal-foreground sm:border-b-transparent'
						: 'border-transparent text-terminal-foreground/40 hover:text-terminal-foreground/70'}"
					role="tab"
					aria-selected={channel === tab.id}
					onclick={() => switchChannel(tab.id)}
				>
					<tab.icon class="size-3" />
					{tab.label}
				</button>
			{/each}
		</nav>
	</div>

	<div class="relative min-h-32 flex-1 sm:min-h-48">
		<div
			class="absolute inset-0 overflow-x-auto overflow-y-auto px-4 py-3"
			bind:this={scrollAreaRef}
			onscroll={handleScroll}
		>
			{#if channel === 'actions'}
				{#if visibleActions.length === 0}
					<div
						class="flex h-full flex-col items-center justify-center gap-1.5 text-terminal-foreground/35"
					>
						<Activity class="size-6" />
						<p class="font-mono text-sm">No activity yet</p>
						<p class="font-mono text-xs">
							{actionsLoaded ? 'Starts, stops, repairs, and mod changes appear here' : 'Loading...'}
						</p>
					</div>
				{:else}
					<div class="font-mono text-xs leading-relaxed text-terminal-foreground">
						{#each visibleActions as a (a.id)}
							{@const details = actionDetails(a)}
							<button
								class="action-line flex w-full items-baseline gap-2 text-left wrap-break-word whitespace-pre-wrap {actionHighlighted(
									a
								)
									? 'action-highlight'
									: ''}"
								onclick={() => toggleExpanded(a)}
							>
								<ChevronRight
									class="size-3 shrink-0 self-center text-terminal-foreground/30 transition-transform {expandedId ===
									a.id
										? 'rotate-90'
										: ''} {details.length === 0 ? 'invisible' : ''}"
								/>
								<span class="shrink-0 text-terminal-foreground/40">{actionTime(a)}</span>
								<span
									class="shrink-0 rounded border px-1 text-[10px] tracking-wide uppercase {AUTOMATION_SOURCES.has(
										a.source
									)
										? 'border-terminal-foreground/10 text-terminal-foreground/50'
										: 'border-sky-600/40 text-sky-700/90 dark:border-sky-400/30 dark:text-sky-300/80'}"
								>
									{a.source}
								</span>
								<span>{a.message}</span>
							</button>
							{#if expandedId === a.id && details.length > 0}
								<div class="action-detail ml-9 grid grid-cols-[auto_1fr] gap-x-4 gap-y-0.5">
									{#each details as [key, value] (key)}
										<span class="text-terminal-foreground/40">{key}</span>
										{#if key === 'trace'}
											<button
												class="w-fit break-all text-amber-700/90 hover:underline dark:text-amber-300/80"
												title="Show only this incident"
												onclick={() => (traceFilter = value)}
											>
												{value}
											</button>
										{:else}
											<span class="break-all text-terminal-foreground/70">{value}</span>
										{/if}
									{/each}
								</div>
							{/if}
						{/each}
					</div>
				{/if}
			{:else if logEntries.length === 0}
				<div
					class="flex h-full flex-col items-center justify-center gap-1.5 text-terminal-foreground/35"
				>
					<ChevronRight class="size-6" />
					<p class="font-mono text-sm">No output</p>
					<p class="font-mono text-xs">
						{[ServerStatus.STOPPED, ServerStatus.ERROR].includes(server.status)
							? 'Start the server to see logs here'
							: 'Waiting for output...'}
					</p>
				</div>
			{:else}
				<div class="font-mono text-xs leading-relaxed text-terminal-foreground">
					{#each logEntries as entry, i (i)}
						<div
							class="log-line break-all whitespace-pre-wrap"
							data-type={entry.source === 'command' || entry.source === 'command_output'
								? entry.source
								: entry.level}
						>
							<!-- eslint-disable-next-line svelte/no-at-html-tags -->
							{@html ansiConverter.toHtml(parseMinecraftColors(entry.message))}
						</div>
					{/each}
				</div>
			{/if}
		</div>

		{#if !autoScroll}
			<button
				class="absolute bottom-3 left-1/2 flex -translate-x-1/2 items-center gap-1.5 rounded-full border border-terminal-foreground/15 bg-terminal/95 px-3 py-1 font-mono text-xs text-terminal-foreground/80 shadow-lg backdrop-blur-sm transition-colors hover:bg-terminal-foreground/10"
				onclick={jumpToBottom}
			>
				<ArrowDown class="size-3" />
				{#if channel === 'server' && unseenLines > 0}
					{unseenLines} new {unseenLines === 1 ? 'line' : 'lines'}
				{:else}
					latest
				{/if}
			</button>
		{/if}
	</div>

	<!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
	<div
		class="relative flex shrink-0 cursor-text items-center gap-2 border-t border-terminal-foreground/8 bg-terminal-foreground/4 px-3.5 py-2.5 transition-colors duration-300"
		class:hidden={channel === 'actions'}
		onclick={() => inputRef?.focus()}
	>
		{#if showCompletions}
			<CommandCompletionOverlay
				tokens={completionTokens}
				usageHints={completionUsageHints}
				selectedIndex={selectedTokenIndex}
				onSelect={selectCompletion}
			/>
		{/if}
		<span
			class="shrink-0 font-mono text-sm font-semibold {canSend
				? 'text-status-ok'
				: 'text-terminal-foreground/25'}"
		>
			❯
		</span>
		<input
			type="text"
			bind:this={inputRef}
			placeholder={canSend
				? 'Type a command, Tab to complete, ↑ for history'
				: 'Server must be running to send commands'}
			bind:value={command}
			disabled={!canSend}
			onkeydown={handleInputKeydown}
			onkeyup={handleCursorMove}
			onclick={handleCursorMove}
			spellcheck="false"
			autocomplete="off"
			class="min-w-0 flex-1 bg-transparent font-mono text-sm text-terminal-foreground outline-none placeholder:text-terminal-foreground/30 disabled:cursor-not-allowed"
		/>
		{#if completionSupported}
			<Tooltip.Root>
				<Tooltip.Trigger>
					<Button
						size="icon"
						variant="ghost"
						onclick={toggleCompletion}
						class="size-7 shrink-0 text-terminal-foreground/45 hover:bg-terminal-foreground/10 hover:text-terminal-foreground {completionEnabled
							? 'text-primary'
							: 'text-terminal-foreground/30'}"
					>
						<Sparkles class="size-3.5" />
					</Button>
				</Tooltip.Trigger>
				<Tooltip.Content>Command completion: {completionEnabled ? 'On' : 'Off'}</Tooltip.Content>
			</Tooltip.Root>
		{/if}
		<Button
			onclick={sendCommand}
			disabled={!canSend || !command.trim()}
			size="sm"
			variant="ghost"
			class="h-7 shrink-0 gap-1.5 px-2.5 font-mono text-xs text-terminal-foreground/60 hover:bg-terminal-foreground/10 hover:text-terminal-foreground disabled:text-terminal-foreground/20"
		>
			<Send class="size-3" />
			run
		</Button>
	</div>
</div>

<ConfirmDialog
	bind:open={clearConfirmOpen}
	title="Clear the console?"
	description="This wipes the stored console history for {server.name} on the panel, for everyone viewing it. Log files on disk are not affected."
	confirmLabel="Clear console"
	destructive
	onConfirm={clearLogs}
/>

<style>
	.log-line {
		padding: 0.125rem 0;
		line-height: 1.45;
	}

	.log-line:hover {
		background-color: color-mix(in oklab, var(--terminal-foreground) 6%, transparent);
	}

	.log-line[data-type='command'] {
		color: var(--status-ok);
		font-weight: 500;
	}

	.log-line[data-type='command']::before {
		content: '❯ ';
		color: var(--status-ok);
		font-weight: bold;
	}

	.log-line[data-type='command_output'] {
		opacity: 0.9;
		padding-left: 1rem;
	}

	.log-line[data-type='warn'] {
		color: var(--status-warn);
	}

	.log-line[data-type='error'],
	.log-line[data-type='fatal'] {
		color: var(--status-danger);
	}

	.action-line {
		padding: 0.2rem 0.375rem;
		line-height: 1.45;
		border-radius: 0.25rem;
	}

	.action-line:hover {
		background-color: color-mix(in oklab, var(--terminal-foreground) 6%, transparent);
	}

	.action-highlight {
		background-color: rgba(139, 92, 246, 0.12);
		box-shadow: inset 2px 0 0 rgba(139, 92, 246, 0.7);
	}

	.action-detail {
		padding: 0.2rem 0.375rem 0.35rem;
		border-left: 1px solid color-mix(in oklab, var(--terminal-foreground) 15%, transparent);
		font-size: 11px;
		line-height: 1.4;
	}
</style>
