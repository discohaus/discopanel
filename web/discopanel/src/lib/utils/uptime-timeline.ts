export type AvailabilityState = 'online' | 'sleeping' | 'stopped' | 'crash' | 'nodata';

export type LifecycleEventKind =
	| 'create'
	| 'start'
	| 'start_failed'
	| 'stop'
	| 'pause'
	| 'wake'
	| 'crash'
	| 'oom'
	| 'boot_failed'
	| 'remove';

export interface LifecycleEvent {
	tsMs: number;
	kind: LifecycleEventKind;
	message?: string;
}

export interface AvailabilitySegment {
	state: AvailabilityState;
	startMs: number;
	endMs: number;
	durationMs: number;
	percent: number;
	reason?: string;
}

export interface AvailabilitySummary {
	segments: AvailabilitySegment[];
	onlineMs: number;
	sleepingMs: number;
	stoppedMs: number;
	crashMs: number;
	trackedMs: number;
	uptimePercent: number | null;
	restarts: number;
	crashes: number;
}

export interface BuildAvailabilityInput {
	fromMs: number;
	toMs: number;
	events: LifecycleEvent[];
	sampleTimestampsMs: number[];
	sampleBucketMs?: number;
	currentStatus: AvailabilityState;
	lastStartedMs?: number | null;
	createdAtMs?: number | null;
}

function eventToState(kind: LifecycleEventKind): AvailabilityState {
	switch (kind) {
		case 'start':
		case 'wake':
			return 'online';
		case 'pause':
			return 'sleeping';
		case 'crash':
		case 'oom':
		case 'boot_failed':
		case 'start_failed':
			return 'crash';
		case 'stop':
		case 'create':
		case 'remove':
			return 'stopped';
	}
}

function isCrashEvent(kind: LifecycleEventKind): boolean {
	return kind === 'crash' || kind === 'oom' || kind === 'boot_failed' || kind === 'start_failed';
}

function buildFromSamples(
	effectiveStartMs: number,
	toMs: number,
	sampleTimestampsMs: number[],
	sampleBucketMs: number,
	currentStatus: AvailabilityState
): Array<{ state: AvailabilityState; startMs: number; endMs: number; reason?: string }> {
	const sorted = sampleTimestampsMs
		.filter((t) => Number.isFinite(t) && t >= effectiveStartMs && t <= toMs)
		.sort((a, b) => a - b);

	if (sorted.length === 0) {
		return [{ state: currentStatus, startMs: effectiveStartMs, endMs: toMs }];
	}

	const gapThreshold = Math.max(sampleBucketMs * 3, 180_000);
	const raw: Array<{ state: AvailabilityState; startMs: number; endMs: number; reason?: string }> =
		[];

	let clusterStart = sorted[0] - effectiveStartMs <= gapThreshold ? effectiveStartMs : sorted[0];
	if (clusterStart > effectiveStartMs) {
		raw.push({ state: 'stopped', startMs: effectiveStartMs, endMs: clusterStart });
	}

	let prev = sorted[0];
	for (let i = 1; i < sorted.length; i++) {
		const ts = sorted[i];
		if (ts - prev > gapThreshold) {
			const clusterEnd = Math.min(prev + sampleBucketMs, ts);
			raw.push({ state: 'online', startMs: clusterStart, endMs: clusterEnd });
			raw.push({ state: 'stopped', startMs: clusterEnd, endMs: ts });
			clusterStart = ts;
		}
		prev = ts;
	}

	const trailingGap = toMs - prev;
	if (trailingGap <= gapThreshold || currentStatus === 'online') {
		raw.push({ state: 'online', startMs: clusterStart, endMs: toMs });
	} else {
		const clusterEnd = Math.min(prev + sampleBucketMs, toMs);
		raw.push({ state: 'online', startMs: clusterStart, endMs: clusterEnd });
		raw.push({ state: currentStatus, startMs: clusterEnd, endMs: toMs });
	}

	return raw;
}

export function buildAvailabilityTimeline(input: BuildAvailabilityInput): AvailabilitySummary {
	const {
		fromMs,
		toMs,
		events,
		sampleTimestampsMs,
		sampleBucketMs = 30_000,
		currentStatus,
		lastStartedMs,
		createdAtMs
	} = input;

	if (!Number.isFinite(fromMs) || !Number.isFinite(toMs) || toMs <= fromMs) {
		return {
			segments: [],
			onlineMs: 0,
			sleepingMs: 0,
			stoppedMs: 0,
			crashMs: 0,
			trackedMs: 0,
			uptimePercent: null,
			restarts: 0,
			crashes: 0
		};
	}

	const rawSegments: Array<{
		state: AvailabilityState;
		startMs: number;
		endMs: number;
		reason?: string;
	}> = [];

	const effectiveStartMs =
		createdAtMs && Number.isFinite(createdAtMs) && createdAtMs > fromMs
			? Math.min(createdAtMs, toMs)
			: fromMs;

	if (effectiveStartMs > fromMs) {
		rawSegments.push({
			state: 'nodata',
			startMs: fromMs,
			endMs: effectiveStartMs,
			reason: 'Before server was created'
		});
	}

	let restarts = 0;
	let crashes = 0;

	if (effectiveStartMs < toMs) {
		const validEvents = events
			.filter((e) => Number.isFinite(e.tsMs) && e.tsMs <= toMs)
			.sort((a, b) => a.tsMs - b.tsMs);

		const beforeStart = validEvents.filter((e) => e.tsMs <= effectiveStartMs);
		const inWindow = validEvents.filter((e) => e.tsMs > effectiveStartMs);

		if (validEvents.length === 0 && sampleTimestampsMs.length > 0) {
			rawSegments.push(
				...buildFromSamples(
					effectiveStartMs,
					toMs,
					sampleTimestampsMs,
					sampleBucketMs,
					currentStatus
				)
			);
		} else {
			let initialState: AvailabilityState;
			let initialReason: string | undefined;

			if (beforeStart.length > 0) {
				const lastBefore = beforeStart[beforeStart.length - 1];
				initialState = eventToState(lastBefore.kind);
				initialReason = lastBefore.message;

				// Reconcile when server has been continuously online from an external start
				if (
					inWindow.length === 0 &&
					currentStatus === 'online' &&
					lastStartedMs &&
					lastStartedMs <= effectiveStartMs
				) {
					initialState = 'online';
					initialReason = undefined;
				}
			} else if (createdAtMs && Math.abs(effectiveStartMs - createdAtMs) < 1000) {
				initialState = 'stopped';
			} else if (
				lastStartedMs &&
				lastStartedMs <= effectiveStartMs &&
				(currentStatus === 'online' || currentStatus === 'sleeping')
			) {
				initialState = inWindow.length === 0 ? currentStatus : 'online';
			} else if (inWindow.length > 0) {
				const firstKind = inWindow[0].kind;
				if (
					firstKind === 'stop' ||
					firstKind === 'pause' ||
					firstKind === 'crash' ||
					firstKind === 'oom'
				) {
					initialState = 'online';
				} else if (firstKind === 'wake') {
					initialState = 'sleeping';
				} else {
					initialState = 'stopped';
				}
			} else if (
				currentStatus === 'online' &&
				lastStartedMs &&
				lastStartedMs > effectiveStartMs &&
				lastStartedMs < toMs
			) {
				initialState = 'stopped';
			} else {
				initialState = currentStatus;
			}

			let cursor = effectiveStartMs;
			let state = initialState;
			let reason = initialReason;
			let seenOnline = state === 'online';

			for (const ev of inWindow) {
				const nextState = eventToState(ev.kind);
				if (isCrashEvent(ev.kind)) {
					crashes += 1;
				}
				if (ev.kind === 'start' && seenOnline) {
					restarts += 1;
				}
				if (nextState === 'online') {
					seenOnline = true;
				}

				if (ev.tsMs > cursor) {
					rawSegments.push({ state, startMs: cursor, endMs: ev.tsMs, reason });
					cursor = ev.tsMs;
				}
				state = nextState;
				reason = ev.message;
			}

			// Reconcile an external container start inside the window
			if (
				currentStatus === 'online' &&
				lastStartedMs &&
				lastStartedMs > cursor &&
				lastStartedMs < toMs &&
				state !== 'online'
			) {
				rawSegments.push({ state, startMs: cursor, endMs: lastStartedMs, reason });
				cursor = lastStartedMs;
				state = 'online';
				reason = undefined;
				if (seenOnline) {
					restarts += 1;
				}
			}

			if (cursor < toMs) {
				rawSegments.push({ state, startMs: cursor, endMs: toMs, reason });
			}
		}
	}

	// Merge adjacent segments that share the same state
	const merged: Array<{
		state: AvailabilityState;
		startMs: number;
		endMs: number;
		reason?: string;
	}> = [];
	for (const seg of rawSegments) {
		if (seg.endMs <= seg.startMs) continue;
		const prev = merged[merged.length - 1];
		if (prev && prev.state === seg.state) {
			prev.endMs = seg.endMs;
			if (!prev.reason && seg.reason) prev.reason = seg.reason;
		} else {
			merged.push({ ...seg });
		}
	}

	const totalSpan = toMs - fromMs;
	let onlineMs = 0;
	let sleepingMs = 0;
	let stoppedMs = 0;
	let crashMs = 0;

	const segments: AvailabilitySegment[] = merged.map((seg) => {
		const durationMs = seg.endMs - seg.startMs;
		switch (seg.state) {
			case 'online':
				onlineMs += durationMs;
				break;
			case 'sleeping':
				sleepingMs += durationMs;
				break;
			case 'stopped':
				stoppedMs += durationMs;
				break;
			case 'crash':
				crashMs += durationMs;
				break;
		}
		return {
			state: seg.state,
			startMs: seg.startMs,
			endMs: seg.endMs,
			durationMs,
			percent: (durationMs / totalSpan) * 100,
			reason: seg.reason
		};
	});

	const trackedMs = onlineMs + sleepingMs + stoppedMs + crashMs;
	const uptimePercent = trackedMs > 0 ? (onlineMs / trackedMs) * 100 : null;

	return {
		segments,
		onlineMs,
		sleepingMs,
		stoppedMs,
		crashMs,
		trackedMs,
		uptimePercent,
		restarts,
		crashes
	};
}
