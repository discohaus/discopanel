import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import { Code, ConnectError } from '@connectrpc/connect';
import {
	applyCompletion,
	hasUnclosedDelimiter,
	type AppliedCompletion,
	type CompletionSnapshot,
	type CompletionToken
} from './apply-completion.ts';
import {
	CompletionSession,
	CompletionStatus,
	type CompletionResponse,
	type CompletionTimerAdapter,
	type KeydownEventLike
} from './completion-session.ts';

interface Deferred<T> {
	promise: Promise<T>;
	resolve: (value: T) => void;
	reject: (error: unknown) => void;
}

function createDeferred<T>(): Deferred<T> {
	let resolve!: (value: T) => void;
	let reject!: (error: unknown) => void;
	const promise = new Promise<T>((res, rej) => {
		resolve = res;
		reject = rej;
	});
	return { promise, resolve, reject };
}

class FakeTimers implements CompletionTimerAdapter {
	private now = 0;
	private nextId = 1;
	private queue = new Map<number, { fireAt: number; callback: () => void }>();

	setTimeout(callback: () => void, ms: number): number {
		const id = this.nextId++;
		this.queue.set(id, { fireAt: this.now + ms, callback });
		return id;
	}

	clearTimeout(id: unknown): void {
		this.queue.delete(id as number);
	}

	get pendingCount(): number {
		return this.queue.size;
	}

	async advance(ms: number): Promise<void> {
		const target = this.now + ms;
		while (true) {
			let earliestId: number | null = null;
			let earliestFireAt = Infinity;
			for (const [id, entry] of this.queue) {
				if (entry.fireAt <= target && entry.fireAt < earliestFireAt) {
					earliestId = id;
					earliestFireAt = entry.fireAt;
				}
			}
			if (earliestId === null) break;
			const entry = this.queue.get(earliestId)!;
			this.queue.delete(earliestId);
			this.now = entry.fireAt;
			entry.callback();
			await flushMicrotasks();
		}
		this.now = target;
		await flushMicrotasks();
	}
}

async function flushMicrotasks(): Promise<void> {
	for (let i = 0; i < 6; i++) {
		await Promise.resolve();
	}
}

function tok(text: string, overrides: Partial<CompletionToken> = {}): CompletionToken {
	return {
		text,
		isOptional: false,
		isArgument: false,
		isStatic: false,
		isPlayer: false,
		tooltip: '',
		...overrides
	};
}

function keyEvent(key: string): KeydownEventLike & { prevented: boolean } {
	const ev = {
		key,
		prevented: false,
		preventDefault() {
			this.prevented = true;
		}
	};
	return ev;
}

interface RecordedFetch {
	serverId: string;
	command: string;
	cursor: number;
	signal: AbortSignal;
	deferred: Deferred<CompletionResponse<CompletionToken>>;
}

async function createReadyHarness(opts: { debounceMs?: number } = {}) {
	const timers = new FakeTimers();
	const fetches: RecordedFetch[] = [];
	const availabilityCalls: Array<{
		serverId: string;
		signal: AbortSignal;
		deferred: Deferred<boolean>;
	}> = [];

	const session = new CompletionSession<CompletionToken>({
		debounceMs: opts.debounceMs ?? 60,
		timers,
		fetcher: (serverId, command, cursor, signal) => {
			const deferred = createDeferred<CompletionResponse<CompletionToken>>();
			fetches.push({ serverId, command, cursor, signal, deferred });
			return deferred.promise;
		},
		availabilityChecker: (serverId, signal) => {
			const deferred = createDeferred<boolean>();
			availabilityCalls.push({ serverId, signal, deferred });
			return deferred.promise;
		}
	});

	session.setServerContext('srv-1', 2, true);
	availabilityCalls[0].deferred.resolve(true);
	await flushMicrotasks();
	assert.equal(session.supported, true);

	return { session, timers, fetches, availabilityCalls };
}

describe('applyCompletion & hasUnclosedDelimiter', () => {
	it('guards against stale snapshot command or cursor mismatch', () => {
		const snapshot: CompletionSnapshot = {
			command: 'ga',
			cursor: 2,
			tokens: [tok('gamemode')],
			usageHints: [],
			replaceStart: 0,
			replaceEnd: 2
		};

		// Typing "gam" after snapshot was created for "ga" must return null, never "gamemode m"
		assert.equal(applyCompletion('gam', 3, snapshot, tok('gamemode')), null);
		assert.equal(applyCompletion('ga', 1, snapshot, tok('gamemode')), null);

		// Matching snapshot applies cleanly
		assert.deepEqual(applyCompletion('ga', 2, snapshot, tok('gamemode')), {
			command: 'gamemode ',
			cursor: 9
		});
	});

	it('preserves trailing arguments without double space when cursor is mid-command', () => {
		const cmd = '/give @p diam 64';
		const cursor = 13; // right after "diam"
		const snapshot: CompletionSnapshot = {
			command: cmd,
			cursor,
			tokens: [tok('minecraft:diamond')],
			usageHints: [],
			replaceStart: 9,
			replaceEnd: 13
		};

		const applied = applyCompletion(cmd, cursor, snapshot, tok('minecraft:diamond'));
		assert.deepEqual(applied, {
			command: '/give @p minecraft:diamond 64',
			cursor: 26
		});
	});

	it('does not insert premature trailing spaces for unclosed delimiters or continuation tokens', () => {
		assert.equal(hasUnclosedDelimiter('@e[type=zom'), true);
		assert.equal(hasUnclosedDelimiter('diamond_sword['), true);
		assert.equal(hasUnclosedDelimiter('{CustomName:"[hello]"'), true);
		assert.equal(hasUnclosedDelimiter('@e[type=zombie]'), false);
		assert.equal(hasUnclosedDelimiter('say "unclosed [ in quote"'), false);
		assert.equal(hasUnclosedDelimiter('say "escaped \\" [ quote"'), false);

		// Selector argument inside unclosed '['
		const selectorSnap: CompletionSnapshot = {
			command: '/kill @e[type=zom',
			cursor: 17,
			tokens: [tok('minecraft:zombie')],
			usageHints: [],
			replaceStart: 14,
			replaceEnd: 17
		};
		assert.deepEqual(
			applyCompletion('/kill @e[type=zom', 17, selectorSnap, tok('minecraft:zombie')),
			{
				command: '/kill @e[type=minecraft:zombie',
				cursor: 30
			}
		);

		// Editing inside already-closed selector: closing ']' is after cursor
		const midSelectorSnap: CompletionSnapshot = {
			command: '/kill @e[type=zom]',
			cursor: 17,
			tokens: [tok('minecraft:zombie')],
			usageHints: [],
			replaceStart: 14,
			replaceEnd: 17
		};
		assert.deepEqual(
			applyCompletion('/kill @e[type=zom]', 17, midSelectorSnap, tok('minecraft:zombie')),
			{
				command: '/kill @e[type=minecraft:zombie]',
				cursor: 30
			}
		);

		// Token ending with continuation delimiter '['
		const compSnap: CompletionSnapshot = {
			command: '/give @p diamond_sw',
			cursor: 19,
			tokens: [tok('diamond_sword[')],
			usageHints: [],
			replaceStart: 9,
			replaceEnd: 19
		};
		assert.deepEqual(applyCompletion('/give @p diamond_sw', 19, compSnap, tok('diamond_sword[')), {
			command: '/give @p diamond_sword[',
			cursor: 23
		});

		// Token ending with ':' / '=' / ',' / '!' / '#' / '/'
		for (const suffix of ['minecraft:', 'type=', 'a,', '!', '#', 'foo/']) {
			const snap: CompletionSnapshot = {
				command: 'cmd x',
				cursor: 5,
				tokens: [tok(suffix)],
				usageHints: [],
				replaceStart: 4,
				replaceEnd: 5
			};
			const res = applyCompletion('cmd x', 5, snap, tok(suffix));
			assert.deepEqual(res, {
				command: `cmd ${suffix}`,
				cursor: 4 + suffix.length
			});
		}
	});

	it('handles Unicode and emoji cursor positions using UTF-16 indices', () => {
		// '🎤' is a surrogate pair (2 UTF-16 code units)
		const cmd = 'say 🎤 al';
		assert.equal(cmd.length, 9);
		const snap: CompletionSnapshot = {
			command: cmd,
			cursor: 9,
			tokens: [tok('alex')],
			usageHints: [],
			replaceStart: 7,
			replaceEnd: 9
		};

		const applied = applyCompletion(cmd, 9, snap, tok('alex'));
		assert.deepEqual(applied, {
			command: 'say 🎤 alex ',
			cursor: 12
		});
	});
});

describe('CompletionSession interactions', () => {
	it('ga -> gam -> fast Tab never produces "gamemode m" and fetches fresh results for gam', async () => {
		const { session, timers, fetches } = await createReadyHarness();

		// 1. User types "ga"
		session.onInputChange('ga', 2);
		await timers.advance(60);
		assert.equal(fetches.length, 1);
		assert.equal(fetches[0].command, 'ga');
		fetches[0].deferred.resolve({
			tokens: [tok('gamemode')],
			usageHints: [],
			replaceStart: 0,
			replaceEnd: 2,
			status: CompletionStatus.READY
		});
		await flushMicrotasks();
		assert.equal(session.visible, true);

		// 2. User types "m" -> "gam", then immediately presses Tab before debounce finishes
		session.onInputChange('gam', 3);
		assert.equal(session.visible, false); // stale snapshot immediately invalidated

		const applied: AppliedCompletion[] = [];
		const tabEv = keyEvent('Tab');
		const handled = session.onKeydown(tabEv, 'gam', 3, {
			onApply: (res) => applied.push(res)
		});

		assert.equal(handled, true);
		assert.equal(tabEv.prevented, true);
		assert.equal(applied.length, 0); // NEVER spliced stale "gamemode" into "gam"
		assert.equal(fetches.length, 2); // Immediate fetch triggered for ('gam', 3)
		assert.equal(fetches[1].command, 'gam');
		assert.equal(fetches[1].cursor, 3);

		// 3. Fresh response arrives for "gam"
		fetches[1].deferred.resolve({
			tokens: [tok('gamemode')],
			usageHints: [],
			replaceStart: 0,
			replaceEnd: 3,
			status: CompletionStatus.READY
		});
		await flushMicrotasks();
		assert.equal(session.visible, true);

		// 4. Now Tab applies cleanly -> "gamemode "
		const tabEv2 = keyEvent('Tab');
		session.onKeydown(tabEv2, 'gam', 3, {
			onApply: (res) => applied.push(res)
		});
		assert.deepEqual(applied, [{ command: 'gamemode ', cursor: 9 }]);
	});

	it('fast Tab arriving even before onInputChange still refuses stale snapshot', async () => {
		const { session, timers, fetches } = await createReadyHarness();

		session.onInputChange('ga', 2);
		await timers.advance(60);
		fetches[0].deferred.resolve({
			tokens: [tok('gamemode')],
			usageHints: [],
			replaceStart: 0,
			replaceEnd: 2,
			status: CompletionStatus.READY
		});
		await flushMicrotasks();
		assert.equal(session.visible, true);

		// Tab arrives with cmd='gam', cursor=3 before onInputChange had a chance to run
		const applied: AppliedCompletion[] = [];
		const tabEv = keyEvent('Tab');
		const handled = session.onKeydown(tabEv, 'gam', 3, {
			onApply: (res) => applied.push(res)
		});

		assert.equal(handled, true);
		assert.equal(applied.length, 0);
		assert.equal(session.visible, false);
		assert.equal(fetches.length, 2);
		assert.equal(fetches[1].command, 'gam');
		assert.equal(fetches[1].cursor, 3);
	});

	it('Escape followed by keyup/onCursorMove stays closed and does not refetch until edit, cursor move, or Tab', async () => {
		const { session, timers, fetches } = await createReadyHarness();

		session.onInputChange('gam', 3);
		await timers.advance(60);
		fetches[0].deferred.resolve({
			tokens: [tok('gamemode')],
			usageHints: [],
			replaceStart: 0,
			replaceEnd: 3,
			status: CompletionStatus.READY
		});
		await flushMicrotasks();
		assert.equal(session.visible, true);

		// Press Escape
		const escEv = keyEvent('Escape');
		assert.equal(session.onKeydown(escEv, 'gam', 3, { onApply: () => {} }), true);
		assert.equal(escEv.prevented, true);
		assert.equal(session.visible, false);

		// Subsequent Escape keyup and click/cursor move at same (cmd, cursor)
		session.onCursorMove('gam', 3, 'Escape');
		session.onCursorMove('gam', 3);
		await timers.advance(200);
		assert.equal(fetches.length, 1);
		assert.equal(session.visible, false);

		// Moving cursor to a new position re-enables completions
		session.onCursorMove('gam', 2, 'ArrowLeft');
		await timers.advance(60);
		assert.equal(fetches.length, 2);
		assert.equal(fetches[1].cursor, 2);

		// Dismiss while request is in-flight aborts it and suppresses keyup
		const escEv2 = keyEvent('Escape');
		assert.equal(session.onKeydown(escEv2, 'gam', 2, { onApply: () => {} }), true);
		assert.equal(fetches[1].signal.aborted, true);
		session.onCursorMove('gam', 2, 'Escape');
		await timers.advance(200);
		assert.equal(fetches.length, 2);

		// Explicit Tab clears dismissal and fetches immediately
		const tabEv = keyEvent('Tab');
		assert.equal(session.onKeydown(tabEv, 'gam', 2, { onApply: () => {} }), true);
		assert.equal(fetches.length, 3);
		assert.equal(fetches[2].cursor, 2);
	});

	it('cancels previous AbortController and ignores out-of-order RPC responses', async () => {
		const { session, timers, fetches } = await createReadyHarness();

		// Request 1: "g"
		session.onInputChange('g', 1);
		await timers.advance(60);
		assert.equal(fetches.length, 1);
		assert.equal(fetches[0].signal.aborted, false);

		// Request 2: "ga" -> must abort request 1
		session.onInputChange('ga', 2);
		assert.equal(fetches[0].signal.aborted, true);
		await timers.advance(60);
		assert.equal(fetches.length, 2);
		assert.equal(fetches[1].signal.aborted, false);

		// Request 2 resolves first
		fetches[1].deferred.resolve({
			tokens: [tok('gamemode')],
			usageHints: [],
			replaceStart: 0,
			replaceEnd: 2,
			status: CompletionStatus.READY
		});
		await flushMicrotasks();
		assert.deepEqual(
			session.tokens.map((t) => t.text),
			['gamemode']
		);

		// Request 1 resolves late (out of order) -> MUST be ignored
		fetches[0].deferred.resolve({
			tokens: [tok('give')],
			usageHints: [],
			replaceStart: 0,
			replaceEnd: 1,
			status: CompletionStatus.READY
		});
		await flushMicrotasks();
		assert.deepEqual(
			session.tokens.map((t) => t.text),
			['gamemode']
		);
		assert.equal(session.snapshot?.command, 'ga');
	});

	it('silently ignores aborted errors without clearing newer state', async () => {
		const { session, timers, fetches } = await createReadyHarness();

		session.onInputChange('g', 1);
		await timers.advance(60);

		session.onInputChange('ga', 2);
		await timers.advance(60);

		fetches[1].deferred.resolve({
			tokens: [tok('gamemode')],
			usageHints: [],
			replaceStart: 0,
			replaceEnd: 2,
			status: CompletionStatus.READY
		});
		await flushMicrotasks();

		// Old aborted request rejects with DOMException AbortError
		fetches[0].deferred.reject(new DOMException('The operation was aborted.', 'AbortError'));
		await flushMicrotasks();
		assert.equal(session.visible, true);
		assert.deepEqual(
			session.tokens.map((t) => t.text),
			['gamemode']
		);
	});

	it('handles usage hints only (0 tokens): Tab does not insert, Escape dismisses', async () => {
		const { session, timers, fetches } = await createReadyHarness();

		session.onInputChange('say ', 4);
		await timers.advance(60);
		fetches[0].deferred.resolve({
			tokens: [],
			usageHints: ['say <message>'],
			replaceStart: 4,
			replaceEnd: 4,
			status: CompletionStatus.READY
		});
		await flushMicrotasks();

		assert.equal(session.visible, true);
		assert.deepEqual(session.usageHints, ['say <message>']);
		assert.equal(session.tokens.length, 0);

		const applied: AppliedCompletion[] = [];
		const tabEv = keyEvent('Tab');
		assert.equal(session.onKeydown(tabEv, 'say ', 4, { onApply: (r) => applied.push(r) }), true);
		assert.equal(tabEv.prevented, true);
		assert.equal(applied.length, 0);
		assert.equal(session.visible, true);

		// Arrow keys are not intercepted when only usage hints are shown
		assert.equal(session.onKeydown(keyEvent('ArrowUp'), 'say ', 4, { onApply: () => {} }), false);

		// Escape dismisses usage hints and stays dismissed on keyup
		const escEv = keyEvent('Escape');
		assert.equal(session.onKeydown(escEv, 'say ', 4, { onApply: () => {} }), true);
		assert.equal(escEv.prevented, true);
		assert.equal(session.visible, false);
		session.onCursorMove('say ', 4, 'Escape');
		await timers.advance(200);
		assert.equal(fetches.length, 1);
	});

	it('supports ArrowUp/ArrowDown wrapping, mouse selectToken, and UNAVAILABLE/NOT_READY status', async () => {
		const { session, timers, fetches } = await createReadyHarness();

		session.onInputChange('gamemode ', 9);
		await timers.advance(60);
		fetches[0].deferred.resolve({
			tokens: [tok('adventure'), tok('creative'), tok('survival')],
			usageHints: ['gamemode <gamemode> [<target>]'],
			replaceStart: 9,
			replaceEnd: 9,
			status: CompletionStatus.READY
		});
		await flushMicrotasks();

		assert.equal(session.selectedIndex, 0);

		// Wrap backwards: 0 -> 2
		session.onKeydown(keyEvent('ArrowUp'), 'gamemode ', 9, { onApply: () => {} });
		assert.equal(session.selectedIndex, 2);

		// Wrap forwards: 2 -> 0 -> 1
		session.onKeydown(keyEvent('ArrowDown'), 'gamemode ', 9, { onApply: () => {} });
		assert.equal(session.selectedIndex, 0);
		session.onKeydown(keyEvent('ArrowDown'), 'gamemode ', 9, { onApply: () => {} });
		assert.equal(session.selectedIndex, 1);

		// Mouse selection applies token and immediately fetches next argument completions
		const applied = session.selectToken(session.tokens[1], 'gamemode ', 9);
		assert.deepEqual(applied, { command: 'gamemode creative ', cursor: 18 });
		assert.equal(fetches.length, 2);
		assert.equal(fetches[1].command, 'gamemode creative ');
		assert.equal(fetches[1].cursor, 18);

		// NOT_READY clears overlay cleanly and records status
		fetches[1].deferred.resolve({
			tokens: [],
			usageHints: [],
			replaceStart: 18,
			replaceEnd: 18,
			status: CompletionStatus.NOT_READY
		});
		await flushMicrotasks();
		assert.equal(session.visible, false);
		assert.equal(session.status, CompletionStatus.NOT_READY);

		// UNAVAILABLE clears overlay cleanly even if payload contains stale data
		session.requestNow('gamemode creative ', 18);
		fetches[2].deferred.resolve({
			tokens: [tok('@a')],
			usageHints: ['should not render'],
			replaceStart: 18,
			replaceEnd: 18,
			status: CompletionStatus.UNAVAILABLE
		});
		await flushMicrotasks();
		assert.equal(session.visible, false);
		assert.equal(session.tokens.length, 0);
		assert.equal(session.usageHints.length, 0);
		assert.equal(session.status, CompletionStatus.UNAVAILABLE);
	});

	it('backs off availability retries (1.5s, 3s, 6s, 30s) and cleans up on destroy or server change', async () => {
		const timers = new FakeTimers();
		const availabilityCalls: Array<{
			serverId: string;
			signal: AbortSignal;
			deferred: Deferred<boolean>;
		}> = [];

		const session = new CompletionSession<CompletionToken>({
			timers,
			fetcher: async () => ({
				tokens: [],
				usageHints: [],
				replaceStart: 0,
				replaceEnd: 0,
				status: CompletionStatus.READY
			}),
			availabilityChecker: (serverId, signal) => {
				const deferred = createDeferred<boolean>();
				availabilityCalls.push({ serverId, signal, deferred });
				return deferred.promise;
			}
		});

		// Server starting/running: initial check returns false (runtime agent not attached yet)
		session.setServerContext('srv-1', 2, true);
		assert.equal(availabilityCalls.length, 1);
		availabilityCalls[0].deferred.resolve(false);
		await flushMicrotasks();
		assert.equal(session.supported, false);

		// Retry 1 at 1500ms -> still false
		await timers.advance(1499);
		assert.equal(availabilityCalls.length, 1);
		await timers.advance(1);
		assert.equal(availabilityCalls.length, 2);
		availabilityCalls[1].deferred.resolve(false);
		await flushMicrotasks();

		// Retry 2 at 3000ms -> still false
		await timers.advance(2999);
		assert.equal(availabilityCalls.length, 2);
		await timers.advance(1);
		assert.equal(availabilityCalls.length, 3);
		availabilityCalls[2].deferred.resolve(false);
		await flushMicrotasks();

		// Retry 3 at 6000ms -> still false (agent disabled)
		await timers.advance(5999);
		assert.equal(availabilityCalls.length, 3);
		await timers.advance(1);
		assert.equal(availabilityCalls.length, 4);
		availabilityCalls[3].deferred.resolve(false);
		await flushMicrotasks();

		await timers.advance(29_999);
		assert.equal(availabilityCalls.length, 4);
		assert.equal(session.supported, false);
		assert.equal(timers.pendingCount, 1);
		await timers.advance(1);
		assert.equal(availabilityCalls.length, 5);

		// Switching server starts fresh check; agent attaches on retry 1
		session.setServerContext('srv-2', 2, true);
		assert.equal(availabilityCalls.length, 6);
		assert.equal(availabilityCalls[5].serverId, 'srv-2');
		availabilityCalls[5].deferred.resolve(false);
		await flushMicrotasks();

		await timers.advance(1500);
		assert.equal(availabilityCalls.length, 7);
		availabilityCalls[6].deferred.resolve(true);
		await flushMicrotasks();
		assert.equal(session.supported, true);
		assert.equal(timers.pendingCount, 0);

		// Destroy aborts in-flight check and cancels pending timers
		session.setServerContext('srv-3', 2, true);
		assert.equal(availabilityCalls.length, 8);
		session.destroy();
		assert.equal(availabilityCalls[7].signal.aborted, true);
		assert.equal(timers.pendingCount, 0);
	});
});

it('allows keyboard focus to leave the console', async () => {
	const { session, fetches } = await createReadyHarness();
	for (const command of ['', 'give']) {
		const event = keyEvent('Tab');
		event.shiftKey = Boolean(command);
		assert.equal(session.onKeydown(event, command, command.length, { onApply: () => {} }), false);
		assert.equal(event.prevented, false);
	}
	assert.equal(fetches.length, 0);
});

it('rechecks availability after losing the agent', async () => {
	const { session, fetches, availabilityCalls, timers } = await createReadyHarness();
	session.requestNow('g', 1);
	fetches[0].deferred.resolve({
		status: CompletionStatus.UNAVAILABLE,
		tokens: [],
		usageHints: [],
		replaceStart: 1,
		replaceEnd: 1
	});
	await flushMicrotasks();
	assert.equal(session.supported, false);
	await timers.advance(1500);
	assert.equal(availabilityCalls.length, 2);
});

it('disables completion without retrying when availability is denied by RBAC', async () => {
	const timers = new FakeTimers();
	let checks = 0;
	const session = new CompletionSession({
		timers,
		availabilityChecker: async () => {
			checks++;
			throw new ConnectError('insufficient permissions', Code.PermissionDenied);
		},
		fetcher: async () => {
			throw new Error('unexpected completion fetch');
		}
	});

	session.setServerContext('srv-1', 2, true);
	await flushMicrotasks();

	assert.equal(checks, 1);
	assert.equal(session.supported, false);
	assert.equal(session.status, CompletionStatus.UNSUPPORTED);
	assert.equal(timers.pendingCount, 0);

	await timers.advance(60_000);
	assert.equal(checks, 1);
	assert.equal(timers.pendingCount, 0);
});

it('recovers from unsupported availability with backoff once JVM advertises support', async () => {
	const timers = new FakeTimers();
	const results: Array<boolean | 'unsupported'> = [
		'unsupported',
		'unsupported',
		'unsupported',
		'unsupported',
		true
	];
	let checks = 0;

	const session = new CompletionSession({
		timers,
		availabilityChecker: async () => results[checks++] ?? 'unsupported',
		fetcher: async () => ({
			tokens: [],
			usageHints: [],
			replaceStart: 0,
			replaceEnd: 0,
			status: CompletionStatus.READY
		})
	});

	session.setServerContext('srv-1', 2, true);
	await flushMicrotasks();
	assert.equal(checks, 1);
	assert.equal(session.supported, false);
	assert.equal(session.status, CompletionStatus.UNSUPPORTED);

	// Backoff 1.5s -> 3s -> 6s -> 30s without any server status or auth change
	await timers.advance(1499);
	assert.equal(checks, 1);
	await timers.advance(1);
	assert.equal(checks, 2);
	assert.equal(session.status, CompletionStatus.UNSUPPORTED);

	await timers.advance(2999);
	assert.equal(checks, 2);
	await timers.advance(1);
	assert.equal(checks, 3);

	await timers.advance(5999);
	assert.equal(checks, 3);
	await timers.advance(1);
	assert.equal(checks, 4);

	// Steady-state 30s interval avoids busy polling
	await timers.advance(29_999);
	assert.equal(checks, 4);
	assert.equal(timers.pendingCount, 1);
	await timers.advance(1);
	assert.equal(checks, 5);
	assert.equal(session.supported, true);
	assert.equal(session.status, CompletionStatus.UNSPECIFIED);
	assert.equal(timers.pendingCount, 0);
});

it('stops retrying when permission is denied after an earlier unsupported check', async () => {
	const timers = new FakeTimers();
	let checks = 0;

	const session = new CompletionSession({
		timers,
		availabilityChecker: async () => {
			checks++;
			if (checks === 1) return 'unsupported';
			throw new ConnectError('insufficient permissions', Code.PermissionDenied);
		},
		fetcher: async () => {
			throw new Error('unexpected completion fetch');
		}
	});

	session.setServerContext('srv-1', 2, true);
	await flushMicrotasks();
	assert.equal(checks, 1);
	assert.equal(timers.pendingCount, 1);

	await timers.advance(1500);
	assert.equal(checks, 2);
	assert.equal(session.supported, false);
	assert.equal(session.status, CompletionStatus.UNSUPPORTED);
	assert.equal(timers.pendingCount, 0);

	await timers.advance(60_000);
	assert.equal(checks, 2);
	assert.equal(timers.pendingCount, 0);
});

it('rechecks availability after an unsupported completion response and recovers', async () => {
	const { session, fetches, availabilityCalls, timers } = await createReadyHarness();

	session.requestNow('g', 1);
	fetches[0].deferred.resolve({
		status: CompletionStatus.UNSUPPORTED,
		tokens: [],
		usageHints: [],
		replaceStart: 1,
		replaceEnd: 1
	});
	await flushMicrotasks();

	assert.equal(session.supported, false);
	assert.equal(session.status, CompletionStatus.UNSUPPORTED);

	await timers.advance(1500);
	assert.equal(availabilityCalls.length, 2);
	availabilityCalls[1].deferred.resolve(true);
	await flushMicrotasks();

	assert.equal(session.supported, true);
	assert.equal(session.status, CompletionStatus.UNSPECIFIED);
	assert.equal(timers.pendingCount, 0);
});

it('stops retrying when a completion RPC fetch is denied by RBAC until auth or server changes', async () => {
	const { session, fetches, availabilityCalls, timers } = await createReadyHarness();

	session.requestNow('gam', 3);
	assert.equal(fetches.length, 1);
	fetches[0].deferred.reject(new ConnectError('insufficient permissions', Code.PermissionDenied));
	await flushMicrotasks();

	assert.equal(session.supported, false);
	assert.equal(session.status, CompletionStatus.UNSUPPORTED);
	assert.equal(session.visible, false);
	assert.equal(timers.pendingCount, 0);

	await timers.advance(1500);
	assert.equal(availabilityCalls.length, 1);
	await timers.advance(60_000);
	assert.equal(availabilityCalls.length, 1);
	assert.equal(timers.pendingCount, 0);

	// Typing does not trigger new fetches while denied.
	session.onInputChange('gamemode', 8);
	await timers.advance(200);
	assert.equal(fetches.length, 1);

	// Re-authenticating rechecks availability and restores completions when permitted.
	session.refreshAvailability();
	assert.equal(availabilityCalls.length, 2);
	assert.equal(availabilityCalls[1].serverId, 'srv-1');
	availabilityCalls[1].deferred.resolve(true);
	await flushMicrotasks();
	assert.equal(session.supported, true);
	assert.equal(session.status, CompletionStatus.UNSPECIFIED);

	// Switching servers after denial also starts a fresh availability check.
	session.requestNow('give', 4);
	fetches[1].deferred.reject(new ConnectError('insufficient permissions', Code.PermissionDenied));
	await flushMicrotasks();
	assert.equal(session.supported, false);
	assert.equal(timers.pendingCount, 0);

	session.setServerContext('srv-2', 2, true);
	assert.equal(availabilityCalls.length, 3);
	assert.equal(availabilityCalls[2].serverId, 'srv-2');
	availabilityCalls[2].deferred.resolve(true);
	await flushMicrotasks();
	assert.equal(session.supported, true);
	assert.equal(session.status, CompletionStatus.UNSPECIFIED);
});

it('still rechecks availability after a transient completion fetch failure', async () => {
	const { session, fetches, availabilityCalls, timers } = await createReadyHarness();

	session.requestNow('g', 1);
	fetches[0].deferred.reject(new ConnectError('upstream unavailable', Code.Unavailable));
	await flushMicrotasks();

	assert.equal(session.supported, false);
	assert.equal(session.status, CompletionStatus.UNAVAILABLE);
	assert.equal(timers.pendingCount, 1);

	await timers.advance(1500);
	assert.equal(availabilityCalls.length, 2);
});

it('ignores permission denial from a cancelled completion fetch', async () => {
	const { session, fetches, availabilityCalls } = await createReadyHarness();

	session.requestNow('g', 1);
	session.requestNow('ga', 2);
	assert.equal(fetches[0].signal.aborted, true);

	fetches[1].deferred.resolve({
		tokens: [tok('gamemode')],
		usageHints: [],
		replaceStart: 0,
		replaceEnd: 2,
		status: CompletionStatus.READY
	});
	await flushMicrotasks();

	fetches[0].deferred.reject(new ConnectError('insufficient permissions', Code.PermissionDenied));
	await flushMicrotasks();

	assert.equal(session.supported, true);
	assert.equal(session.visible, true);
	assert.equal(session.status, CompletionStatus.READY);
	assert.equal(availabilityCalls.length, 1);
});
