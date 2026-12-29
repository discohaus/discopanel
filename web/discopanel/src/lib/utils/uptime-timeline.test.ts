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

	it('reconciles external stop with samples and live status when prior start event exists', () => {
		const fromMs = toMs - 60 * MIN;
		const samples: number[] = [];
		for (let t = fromMs; t <= fromMs + 29 * MIN + 30_000; t += 30_000) samples.push(t);

		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [{ tsMs: fromMs - 10 * MIN, kind: 'start', message: 'started the server' }],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'stopped',
			lastStartedMs: fromMs - 10 * MIN
		});

		assert.equal(res.onlineMs, 30 * MIN);
		assert.equal(res.stoppedMs, 30 * MIN);
		assert.equal(res.uptimePercent, 50);
		assert.equal(res.restarts, 0);
		assert.deepEqual(
			res.segments.map((s) => s.state),
			['online', 'stopped']
		);
	});

	it('handles delayed crash replay after Docker external restart without ending crashed', () => {
		const fromMs = toMs - 60 * MIN;
		const restartMs = fromMs + 30 * MIN;
		const samples: number[] = [];
		for (let t = fromMs; t <= toMs; t += 30_000) samples.push(t);

		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: fromMs - 10 * MIN, kind: 'start', message: 'started the server' },
				{ tsMs: restartMs + 20_000, kind: 'crash', message: 'server crashed (exit code 137)' }
			],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'online',
			lastStartedMs: restartMs
		});

		assert.equal(res.crashes, 1);
		assert.equal(res.restarts, 1);
		assert.equal(res.segments[res.segments.length - 1].state, 'online');
		assert.ok(res.segments.some((s) => s.state === 'crash'));
		assert.ok(res.uptimePercent !== null && res.uptimePercent > 99);
	});

	it('uses actual exit time when provided on a delayed crash report', () => {
		const fromMs = toMs - 60 * MIN;
		const exitMs = fromMs + 28 * MIN;
		const restartMs = fromMs + 30 * MIN;
		const samples: number[] = [];
		for (let t = fromMs; t <= fromMs + 27 * MIN + 30_000; t += 30_000) samples.push(t);
		for (let t = restartMs; t <= toMs; t += 30_000) samples.push(t);

		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: fromMs - 10 * MIN, kind: 'start' },
				{
					tsMs: restartMs + 20_000,
					occurredAtMs: exitMs,
					kind: 'oom',
					message: 'server was killed after OOM'
				}
			],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'online',
			lastStartedMs: restartMs
		});

		assert.equal(res.crashes, 1);
		assert.equal(res.restarts, 1);
		assert.equal(res.crashMs, 2 * MIN);
		assert.equal(res.onlineMs, 58 * MIN);
		assert.deepEqual(
			res.segments.map((s) => s.state),
			['online', 'crash', 'online']
		);
	});

	it('preserves genuine unrecovered crash when server stays down', () => {
		const fromMs = toMs - 60 * MIN;
		const crashMs = fromMs + 30 * MIN;
		const samples: number[] = [];
		for (let t = fromMs; t <= crashMs - 30_000; t += 30_000) samples.push(t);

		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: fromMs - 10 * MIN, kind: 'start' },
				{ tsMs: crashMs, kind: 'crash', message: 'server crashed (exit code 1)' }
			],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'crash',
			lastStartedMs: fromMs - 10 * MIN
		});

		assert.equal(res.crashes, 1);
		assert.equal(res.restarts, 0);
		assert.equal(res.onlineMs, 30 * MIN);
		assert.equal(res.crashMs, 30 * MIN);
		assert.equal(res.uptimePercent, 50);
		assert.deepEqual(
			res.segments.map((s) => s.state),
			['online', 'crash']
		);
	});

	it('counts an external restart with no crash event while status remains online', () => {
		const fromMs = toMs - 60 * MIN;
		const restartMs = fromMs + 30 * MIN;
		const samples: number[] = [];
		for (let t = fromMs; t <= toMs; t += 30_000) samples.push(t);

		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [{ tsMs: fromMs - 10 * MIN, kind: 'start', message: 'started the server' }],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'online',
			lastStartedMs: restartMs
		});

		assert.equal(res.restarts, 1);
		assert.equal(res.crashes, 0);
		assert.equal(res.uptimePercent, 100);
		assert.deepEqual(
			res.segments.map((s) => s.state),
			['online']
		);
	});

	it('does not double-count a panel start when Docker StartedAt and action timestamp differ slightly', () => {
		const fromMs = toMs - 60 * MIN;
		const dockerStartMs = fromMs + 30 * MIN;
		const samples: number[] = [];
		for (let t = fromMs; t <= fromMs + 28 * MIN; t += 30_000) samples.push(t);
		for (let t = dockerStartMs; t <= toMs; t += 30_000) samples.push(t);

		// Docker StartedAt slightly before panel action timestamp (typical manager.go order)
		const beforeAction = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: fromMs - 10 * MIN, kind: 'start' },
				{ tsMs: fromMs + 28 * MIN + 30_000, kind: 'stop' },
				{ tsMs: dockerStartMs + 3_000, kind: 'start' }
			],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'online',
			lastStartedMs: dockerStartMs
		});
		assert.equal(beforeAction.restarts, 1);

		// Docker StartedAt slightly after panel action timestamp
		const afterAction = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: fromMs - 10 * MIN, kind: 'start' },
				{ tsMs: fromMs + 28 * MIN + 30_000, kind: 'stop' },
				{ tsMs: dockerStartMs - 4_000, kind: 'start' }
			],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'online',
			lastStartedMs: dockerStartMs
		});
		assert.equal(afterAction.restarts, 1);

		// Panel start from stopped with slight timestamp skew is not counted as a restart
		const fromStopped = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: fromMs - 10 * MIN, kind: 'stop' },
				{ tsMs: dockerStartMs + 3_000, kind: 'start' }
			],
			sampleTimestampsMs: samples.filter((t) => t >= dockerStartMs),
			sampleBucketMs: 30_000,
			currentStatus: 'online',
			lastStartedMs: dockerStartMs
		});
		assert.equal(fromStopped.restarts, 0);
	});

	it('handles delayed crash replay after a panel start without double-counting restarts', () => {
		const fromMs = toMs - 60 * MIN;
		const restartMs = fromMs + 30 * MIN;
		const samples: number[] = [];
		for (let t = fromMs; t <= toMs; t += 30_000) samples.push(t);

		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: fromMs - 10 * MIN, kind: 'start' },
				{ tsMs: restartMs + 2_000, kind: 'start' },
				{ tsMs: restartMs + 20_000, kind: 'crash', message: 'server crashed (exit code 137)' }
			],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'online',
			lastStartedMs: restartMs
		});

		assert.equal(res.crashes, 1);
		assert.equal(res.restarts, 1);
		assert.equal(res.segments[res.segments.length - 1].state, 'online');
		assert.ok(res.uptimePercent !== null && res.uptimePercent > 99);
	});

	it('preserves a genuine recent crash when no samples arrive after it', () => {
		const fromMs = toMs - 60 * MIN;
		const restartMs = fromMs + 30 * MIN;
		const crashMs = toMs - 20_000;
		const samples: number[] = [];
		for (let t = fromMs; t <= toMs - 30_000; t += 30_000) samples.push(t);

		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [
				{ tsMs: fromMs - 10 * MIN, kind: 'start' },
				{ tsMs: crashMs, kind: 'crash', message: 'server crashed (exit code 1)' }
			],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'online',
			lastStartedMs: restartMs
		});

		assert.equal(res.crashes, 1);
		assert.equal(res.segments[res.segments.length - 1].state, 'crash');
	});

	it('reflects an unrecorded stopped gap before an external restart', () => {
		const fromMs = toMs - 60 * MIN;
		const restartMs = fromMs + 45 * MIN;
		const samples: number[] = [];
		for (let t = fromMs; t <= fromMs + 14 * MIN + 30_000; t += 30_000) samples.push(t);
		for (let t = restartMs; t <= toMs; t += 30_000) samples.push(t);

		const res = buildAvailabilityTimeline({
			fromMs,
			toMs,
			events: [{ tsMs: fromMs - 10 * MIN, kind: 'start' }],
			sampleTimestampsMs: samples,
			sampleBucketMs: 30_000,
			currentStatus: 'online',
			lastStartedMs: restartMs
		});

		assert.equal(res.onlineMs, 30 * MIN);
		assert.equal(res.stoppedMs, 30 * MIN);
		assert.equal(res.uptimePercent, 50);
		assert.equal(res.restarts, 1);
		assert.deepEqual(
			res.segments.map((s) => s.state),
			['online', 'stopped', 'online']
		);
	});
});

describe('Docker start reconciliation', () => {
	const fromMs = Date.UTC(2026, 11, 29);
	const at = (minute: number) => fromMs + minute * MIN;
	const window = { fromMs, toMs: at(60), currentStatus: 'online' as const };

	it('keeps a confirmed exit after the current container started', () => {
		const res = buildAvailabilityTimeline({
			...window,
			events: [
				{ kind: 'start', tsMs: at(10) },
				{ kind: 'crash', tsMs: at(40), occurredAtMs: at(39) }
			],
			lastStartedMs: at(10),
			sampleTimestampsMs: [at(10), at(38), at(41), at(59)]
		});
		assert.equal(res.segments.find((s) => s.state === 'crash')?.startMs, at(39));
		assert.equal(res.crashMs, 2 * MIN);
	});

	it('counts a rapid restart after a confirmed crash before the next sample', () => {
		const res = buildAvailabilityTimeline({
			...window,
			events: [
				{ kind: 'start', tsMs: at(59) },
				{ kind: 'crash', tsMs: at(59.9), occurredAtMs: at(59.3) }
			],
			lastStartedMs: at(59.5),
			sampleTimestampsMs: []
		});
		assert.equal(res.restarts, 1);
		assert.equal(res.crashMs, 12_000);
		assert.equal(res.segments.at(-1)?.state, 'online');
	});

	it('keeps earlier sample gaps when Docker supplies the only start', () => {
		const res = buildAvailabilityTimeline({
			...window,
			events: [],
			lastStartedMs: at(40),
			sampleTimestampsMs: Array.from({ length: 120 }, (_, i) => at(i / 2)).filter(
				(t) => t < at(10) || (t >= at(20) && t < at(30)) || t >= at(40)
			)
		});
		assert.equal(res.stoppedMs, 20 * MIN);
		assert.equal(res.onlineMs, 40 * MIN);
		assert.equal(res.restarts, 1);
	});
});

it('ends a historical crash when samples resume before the next panel stop', () => {
	const at = (minute: number) => minute * MIN;
	const res = buildAvailabilityTimeline({
		fromMs: 0,
		toMs: HOUR,
		events: [
			{ kind: 'start', tsMs: -MIN },
			{ kind: 'crash', tsMs: at(10), occurredAtMs: at(10) },
			{ kind: 'stop', tsMs: at(30) },
			{ kind: 'start', tsMs: at(40) }
		],
		currentStatus: 'online',
		lastStartedMs: at(40),
		sampleTimestampsMs: Array.from({ length: 120 }, (_, i) => at(i / 2)).filter(
			(t) => t < at(10) || (t >= at(20) && t < at(30)) || t >= at(40)
		)
	});
	assert.equal(res.crashMs, 10 * MIN);
	assert.equal(res.onlineMs, 40 * MIN);
	assert.equal(res.restarts, 2);
});

it('keeps earlier sample gaps when the last action predates the window', () => {
	const res = buildAvailabilityTimeline({
		fromMs: 0,
		toMs: HOUR,
		events: [{ kind: 'start', tsMs: -MIN }],
		currentStatus: 'online',
		lastStartedMs: 40 * MIN,
		sampleTimestampsMs: Array.from({ length: 120 }, (_, i) => (i * MIN) / 2).filter(
			(t) => t < 10 * MIN || (t >= 20 * MIN && t < 30 * MIN) || t >= 40 * MIN
		)
	});
	assert.equal(res.stoppedMs, 20 * MIN);
	assert.equal(res.onlineMs, 40 * MIN);
});

it('ignores stale live samples and bounds a historical recovery by its last sample', () => {
	const timeline = (samples: number[]) =>
		buildAvailabilityTimeline({
			fromMs: 0,
			toMs: HOUR,
			events: [
				{ kind: 'start', tsMs: -MIN },
				{ kind: 'stop', tsMs: 10 * MIN },
				{ kind: 'start', tsMs: 50 * MIN }
			],
			lastStartedMs: 50 * MIN,
			currentStatus: 'online',
			sampleTimestampsMs: [10 * MIN + 1000, 10 * MIN + 6000, ...samples]
		});
	const stopped = timeline([]);
	assert.equal(stopped.stoppedMs, 40 * MIN);
	assert.equal(stopped.restarts, 1);
	const recovered = timeline(Array.from({ length: 20 }, (_, i) => (20 + i / 2) * MIN));
	assert.equal(recovered.stoppedMs, 30 * MIN);
	assert.equal(recovered.onlineMs, 30 * MIN);
	assert.equal(recovered.restarts, 2);
});

it('keeps recovery before an external stop without a final panel action', () => {
	const res = buildAvailabilityTimeline({
		fromMs: 0,
		toMs: HOUR,
		events: [
			{ kind: 'start', tsMs: -MIN },
			{ kind: 'crash', tsMs: 10 * MIN, occurredAtMs: 10 * MIN }
		],
		currentStatus: 'stopped',
		sampleTimestampsMs: Array.from({ length: 60 }, (_, i) => (20 + i / 2) * MIN)
	});
	assert.equal(res.crashMs, 10 * MIN);
	assert.equal(res.stoppedMs, 10 * MIN);
	assert.equal(res.onlineMs, 40 * MIN);
	assert.equal(res.restarts, 1);
});
