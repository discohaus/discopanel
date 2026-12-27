import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import type { debounce as debounceFn } from './debounce';

const { debounce } = (await import(new URL('./debounce.ts', import.meta.url).href)) as {
	debounce: typeof debounceFn;
};

function sleep(ms: number): Promise<void> {
	return new Promise((resolve) => setTimeout(resolve, ms));
}

describe('debounce', () => {
	it('delays invocation and forwards arguments', async () => {
		const calls: Array<[string, number]> = [];
		const debounced = debounce((a: string, b: number) => {
			calls.push([a, b]);
		}, 30);

		debounced('hello', 42);
		assert.deepEqual(calls, []);

		await sleep(50);
		assert.deepEqual(calls, [['hello', 42]]);
	});

	it('coalesces rapid calls and invokes once with the latest arguments', async () => {
		const calls: string[] = [];
		const debounced = debounce((value: string) => {
			calls.push(value);
		}, 40);

		debounced('first');
		await sleep(15);
		debounced('second');
		await sleep(15);
		debounced('third');

		assert.deepEqual(calls, []);
		await sleep(60);
		assert.deepEqual(calls, ['third']);
	});

	it('cancels a pending trailing invocation', async () => {
		let count = 0;
		const debounced = debounce(() => {
			count += 1;
		}, 30);

		debounced();
		debounced.cancel();

		await sleep(50);
		assert.equal(count, 0);
	});

	it('supports leading-only mode and resets after the wait window', async () => {
		const calls: string[] = [];
		const debounced = debounce(
			(value: string) => {
				calls.push(value);
			},
			40,
			{ leading: true, trailing: false }
		);

		debounced('first');
		debounced('second');
		assert.deepEqual(calls, ['first']);

		await sleep(60);
		assert.deepEqual(calls, ['first']);

		debounced('third');
		assert.deepEqual(calls, ['first', 'third']);
		debounced.cancel();
	});
});
