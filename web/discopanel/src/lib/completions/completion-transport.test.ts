import { it } from 'node:test';
import assert from 'node:assert/strict';
import { CompletionTransport } from './completion-transport.ts';
import { CompletionStatus } from './completion-session.ts';

const empty = {
	tokens: [],
	usageHints: [],
	replaceStart: 1,
	replaceEnd: 1,
	status: CompletionStatus.READY
};
const reply = { ...empty, serverId: 's', command: 'g', cursor: 1 };
it('routes identical inputs by ID across consoles and keeps valid empty or not-ready replies', async () => {
	const ids: number[] = [];
	const socket = new CompletionTransport((q) => {
		ids.push(q.consoleId);
		return true;
	});
	const unexpected = async () => {
		throw Error('unexpected RPC');
	};
	const fetch = socket.forConsole(unexpected);
	const other = socket.forConsole(unexpected);
	const signal = new AbortController().signal;
	const first = fetch('s', 'g', 1, signal);
	const second = other('s', 'g', 1, signal);
	socket.receive({ ...reply, requestId: 2, status: CompletionStatus.NOT_READY });
	socket.receive({ ...reply, requestId: 1 });
	assert.notEqual(ids[0], ids[1]);
	assert.equal((await first).status, CompletionStatus.READY);
	assert.equal((await second).status, CompletionStatus.NOT_READY);
});
it('falls back once on disconnect, failed send, malformed response or timeout and never after abort', async () => {
	for (const mode of ['disconnect', 'failed', 'throw', 'timeout', 'mismatch', 'abort']) {
		let calls = 0;
		const socket = new CompletionTransport(() => {
			if (mode === 'throw') throw Error();
			return mode !== 'failed';
		}, 10);
		const fetch = socket.forConsole(async () => {
			calls++;
			return empty;
		});
		const abort = new AbortController();
		const result = fetch('s', 'g', 1, abort.signal);
		if (mode === 'disconnect') socket.disconnect();
		if (mode === 'mismatch') socket.receive({ ...reply, requestId: 1, cursor: 0 });
		if (mode === 'abort') abort.abort();
		if (mode === 'abort') await assert.rejects(result, { name: 'AbortError' });
		else assert.equal(await result, empty);
		socket.receive({ ...reply, requestId: 1 });
		assert.equal(calls, mode === 'abort' ? 0 : 1, mode);
	}
});

it('uses RPC for a legacy socket until the next connection', async () => {
	let sent = 0;
	let calls = 0;
	const socket = new CompletionTransport(() => {
		sent++;
		return true;
	}, 20);
	const fetch = socket.forConsole(async () => {
		calls++;
		return empty;
	});
	const signal = new AbortController().signal;
	const first = fetch('s', 'g', 1, signal);
	socket.receive({ ...reply, requestId: 0, status: CompletionStatus.UNSPECIFIED });
	await first;
	await fetch('s', 'g', 1, signal);
	assert.equal(sent, 1);
	assert.equal(calls, 2);
	socket.disconnect();
	const fresh = fetch('s', 'g', 1, signal);
	socket.receive({ ...reply, requestId: 2 });
	await fresh;
	assert.equal(sent, 2);
	assert.equal(calls, 2);
});
