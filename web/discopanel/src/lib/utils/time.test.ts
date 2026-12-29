import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import type { formatDuration as formatDurationFn } from './time';

const { formatDuration } = (await import(new URL('./time.ts', import.meta.url).href)) as {
	formatDuration: typeof formatDurationFn;
};

describe('formatDuration', () => {
	it('formats sub-minute, minute, hour, and day durations', () => {
		assert.equal(formatDuration(0), '0m');
		assert.equal(formatDuration(-5_000), '0m');
		assert.equal(formatDuration(45_000), '45s');
		assert.equal(formatDuration(12 * 60_000), '12m');
		assert.equal(formatDuration(3 * 3_600_000), '3h');
		assert.equal(formatDuration(3 * 3_600_000 + 15 * 60_000), '3h 15m');
		assert.equal(formatDuration(2 * 86_400_000), '2d');
		assert.equal(formatDuration(2 * 86_400_000 + 4 * 3_600_000), '2d 4h');
	});
});
