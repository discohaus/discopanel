import assert from 'node:assert/strict';
import { it } from 'node:test';
import type { createUptimeRefresh as createFn } from './uptime-refresh';

const { createUptimeRefresh } = (await import(
	new URL('./uptime-refresh.ts', import.meta.url).href
)) as {
	createUptimeRefresh: typeof createFn;
};

it('advances the window and picks up late actions without samples or status changes', async (t) => {
	t.mock.timers.enable({ apis: ['Date', 'setInterval'], now: 1_000 });
	const times: number[] = [];
	const cursors: bigint[] = [];
	const poll = createUptimeRefresh(
		async (after) => {
			cursors.push(after);
			return [{ id: after + 1n }];
		},
		() => {},
		(now) => times.push(now)
	);
	await poll.refresh();
	t.mock.timers.tick(30_000);
	assert.deepEqual(times, [1_000, 31_000]);
	assert.deepEqual(cursors, [0n, 1n]);
	poll.dispose();
	t.mock.timers.tick(30_000);
	assert.equal(times.length, 2);
});

it('drains full action pages and resumes from the newest id', async () => {
	const rows = Array.from({ length: 2001 }, (_, i) => ({ id: BigInt(i + 1) }));
	const cursors: bigint[] = [];
	const ids: bigint[] = [];
	const poll = createUptimeRefresh(
		async (after) => {
			cursors.push(after);
			return rows.filter((row) => row.id > after).slice(0, 2000);
		},
		(page) => ids.push(...page.map((row) => row.id)),
		() => {}
	);
	try {
		await poll.refresh();
		await poll.refresh();
		assert.deepEqual(cursors, [0n, 2000n, 2001n]);
		assert.equal(ids.length, 2001);
	} finally {
		poll.dispose();
	}
});

it('ignores a late response after switching servers', async () => {
	const received: bigint[] = [];
	const poll = createUptimeRefresh(
		async () => [{ id: 5n }],
		(page) => received.push(...page.map((row) => row.id)),
		() => {}
	);
	const pending = poll.refresh();
	poll.dispose();
	await pending;
	assert.deepEqual(received, []);
});
