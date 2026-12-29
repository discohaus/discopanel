import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import type { buildAvailabilityTimeline as buildFn } from './uptime-timeline';

const { buildAvailabilityTimeline } = (await import(
	new URL('./uptime-timeline.ts', import.meta.url).href
)) as {
	buildAvailabilityTimeline: typeof buildFn;
};

const MIN = 60_000;
const HOUR = 60 * MIN;

describe('buildAvailabilityTimeline', () => {
	const toMs = Date.UTC(2026, 11, 29, 17, 0, 0);

	it('reports 100% uptime for a server running since before the window', () => {
		const fromMs = toMs - 24 * HOUR;
		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [{ tsMs: fromMs - 12 * HOUR, kind: 'start', message: 'started the server' }],
			sampleTimestampsMs: [],
			currentStatus: 'online',
			lastStartedMs: fromMs - 12 * HOUR
		});

		assert.equal(res.uptimePercent, 100);
		assert.equal(res.onlineMs, 24 * HOUR);
		assert.equal(res.restarts, 0);
		assert.equal(res.crashes, 0);
		assert.equal(res.segments.length, 1);
		assert.equal(res.segments[0].state, 'online');
	});

	it('tracks crash, restart, and pause intervals accurately', () => {
		const fromMs = toMs - 10 * HOUR;
		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: fromMs - 2 * HOUR, kind: 'start' },
				{ tsMs: fromMs + 4 * HOUR, kind: 'oom', message: 'server was killed after OOM' },
				{ tsMs: fromMs + 5 * HOUR, kind: 'start', message: 'started the server' },
				{ tsMs: fromMs + 8 * HOUR, kind: 'pause', message: 'paused the idle server' },
				{ tsMs: fromMs + 9 * HOUR, kind: 'wake', message: 'woke the server' }
			],
			sampleTimestampsMs: [],
			currentStatus: 'online'
		});

		assert.equal(res.onlineMs, 8 * HOUR);
		assert.equal(res.crashMs, 1 * HOUR);
		assert.equal(res.sleepingMs, 1 * HOUR);
		assert.equal(res.uptimePercent, 80);
		assert.equal(res.restarts, 1);
		assert.equal(res.crashes, 1);
		assert.deepEqual(
			res.segments.map((s) => s.state),
			['online', 'crash', 'online', 'sleeping', 'online']
		);
	});

	it('excludes pre-creation time from uptime percentage', () => {
		const fromMs = toMs - 24 * HOUR;
		const createdAtMs = toMs - 4 * HOUR;
		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: createdAtMs, kind: 'create' },
				{ tsMs: createdAtMs + 1 * HOUR, kind: 'start' }
			],
			sampleTimestampsMs: [],
			currentStatus: 'online',
			createdAtMs
		});

		assert.equal(res.trackedMs, 4 * HOUR);
		assert.equal(res.onlineMs, 3 * HOUR);
		assert.equal(res.stoppedMs, 1 * HOUR);
		assert.equal(res.uptimePercent, 75);
		assert.equal(res.restarts, 0);
		assert.deepEqual(
			res.segments.map((s) => s.state),
			['nodata', 'stopped', 'online']
		);
	});

	it('falls back to sample clusters when lifecycle ledger is empty', () => {
		const fromMs = toMs - 60 * MIN;
		const samples: number[] = [];
		for (let t = fromMs; t <= fromMs + 20 * MIN; t += 30_000) samples.push(t);
		for (let t = fromMs + 40 * MIN; t <= toMs; t += 30_000) samples.push(t);

		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'online'
		});

		assert.equal(res.segments.length, 3);
		assert.deepEqual(
			res.segments.map((s) => s.state),
			['online', 'stopped', 'online']
		);
		assert.ok(res.uptimePercent !== null && res.uptimePercent > 65 && res.uptimePercent < 70);
	});

	it('infers online before first stop event when earlier events are missing', () => {
		const fromMs = toMs - 4 * HOUR;
		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [{ tsMs: fromMs + 3 * HOUR, kind: 'stop', message: 'stopped the server' }],
			sampleTimestampsMs: [],
			currentStatus: 'stopped'
		});

		assert.equal(res.onlineMs, 3 * HOUR);
		assert.equal(res.stoppedMs, 1 * HOUR);
		assert.equal(res.uptimePercent, 75);
	});
});
