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
	occurredAtMs?: number;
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

interface NormalizedEvent {
	tsMs: number;
	occurredAtMs?: number;
	kind: LifecycleEventKind;
	message?: string;
	synthetic?: boolean;
}

// Tolerance for matching a Docker StartedAt timestamp to a panel SERVER_START action
const START_MATCH_WINDOW_MS = 120_000;
// Minimal visible crash duration when a delayed replay follows a sub-interval restart
const CRASH_BLIP_MS = 1_000;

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

function isOnlineTransition(kind: LifecycleEventKind): boolean {
	return kind === 'start' || kind === 'wake';
}

function sortEvents(events: NormalizedEvent[]): NormalizedEvent[] {
	return events.sort((a, b) => {
		if (a.tsMs !== b.tsMs) return a.tsMs - b.tsMs;
		// Place stop/crash events before start/wake at identical timestamps
		const aOnline = isOnlineTransition(a.kind) ? 1 : 0;
		const bOnline = isOnlineTransition(b.kind) ? 1 : 0;
		return aOnline - bOnline;
	});
}

function hasMatchingStart(events: NormalizedEvent[], targetMs: number): boolean {
	for (const ev of events) {
		if (ev.kind !== 'start') continue;
		if (Math.abs(ev.tsMs - targetMs) > START_MATCH_WINDOW_MS) continue;
		const lo = Math.min(ev.tsMs, targetMs);
		const hi = Math.max(ev.tsMs, targetMs);
		const separatedByStop = events.some(
			(other) =>
				other !== ev &&
				other.tsMs > lo &&
				other.tsMs < hi &&
				(other.kind === 'stop' ||
					other.kind === 'remove' ||
					other.kind === 'create' ||
					isCrashEvent(other.kind))
		);
		if (!separatedByStop) return true;
	}
	return false;
}

function lastSampleStrictlyBefore(sortedSamples: number[], cutoffMs: number): number | undefined {
	for (let i = sortedSamples.length - 1; i >= 0; i--) {
		if (sortedSamples[i] < cutoffMs) return sortedSamples[i];
	}
	return undefined;
}

function buildFromSamples(
	effectiveStartMs: number,
	toMs: number,
	sortedSamples: number[],
	sampleBucketMs: number,
	currentStatus: AvailabilityState
): Array<{ state: AvailabilityState; startMs: number; endMs: number; reason?: string }> {
	const inRange = sortedSamples.filter((t) => t >= effectiveStartMs && t <= toMs);
	if (inRange.length === 0) {
		return [{ state: currentStatus, startMs: effectiveStartMs, endMs: toMs }];
	}

	const gapThreshold = Math.max(sampleBucketMs * 3, 180_000);
	const raw: Array<{ state: AvailabilityState; startMs: number; endMs: number; reason?: string }> =
		[];

	let clusterStart = inRange[0] - effectiveStartMs <= gapThreshold ? effectiveStartMs : inRange[0];
	if (clusterStart > effectiveStartMs) {
		raw.push({ state: 'stopped', startMs: effectiveStartMs, endMs: clusterStart });
	}

	let prev = inRange[0];
	for (let i = 1; i < inRange.length; i++) {
		const ts = inRange[i];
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
		const sortedSamples = sampleTimestampsMs
			.filter((t) => Number.isFinite(t) && t >= effectiveStartMs && t <= toMs)
			.sort((a, b) => a - b);
		const gapThreshold = Math.max(sampleBucketMs * 3, 180_000);

		const validEvents: NormalizedEvent[] = sortEvents(
			events
				.filter((e) => Number.isFinite(e.tsMs))
				.map((e) => {
					const hasOccurred =
						e.occurredAtMs !== undefined &&
						Number.isFinite(e.occurredAtMs) &&
						e.occurredAtMs > 0 &&
						e.occurredAtMs <= e.tsMs;
					return {
						tsMs: hasOccurred ? e.occurredAtMs! : e.tsMs,
						occurredAtMs: hasOccurred ? e.occurredAtMs : undefined,
						kind: e.kind,
						message: e.message
					};
				})
				.filter((e) => e.tsMs <= toMs)
		);

		const hasLiveStartInWindow =
			lastStartedMs !== undefined &&
			lastStartedMs !== null &&
			Number.isFinite(lastStartedMs) &&
			lastStartedMs > effectiveStartMs &&
			lastStartedMs <= toMs &&
			(currentStatus === 'online' || currentStatus === 'sleeping');

		const hadExplicitEvents = validEvents.length > 0;

		// Anchor delayed crash replays recorded after Docker already restarted the container
		if (hasLiveStartInWindow && currentStatus === 'online') {
			let reanchored = false;
			for (const ev of validEvents) {
				if (ev.occurredAtMs !== undefined || !isCrashEvent(ev.kind) || ev.tsMs < lastStartedMs)
					continue;
				const hasLaterRecovery = validEvents.some(
					(other) => other !== ev && isOnlineTransition(other.kind) && other.tsMs > ev.tsMs
				);
				if (hasLaterRecovery) continue;

				const hasRecoveryEvidence =
					sortedSamples.length > 0
						? sortedSamples.some((t) => t > ev.tsMs)
						: ev.tsMs - lastStartedMs <= START_MATCH_WINDOW_MS && toMs - ev.tsMs >= sampleBucketMs;
				if (!hasRecoveryEvidence) continue;

				const lastBefore = lastSampleStrictlyBefore(sortedSamples, lastStartedMs);
				if (lastBefore !== undefined && lastBefore + sampleBucketMs < lastStartedMs) {
					ev.tsMs = Math.max(effectiveStartMs, lastBefore + sampleBucketMs);
				} else {
					ev.tsMs = Math.max(effectiveStartMs, lastStartedMs - CRASH_BLIP_MS);
				}
				reanchored = true;
			}
			if (reanchored) {
				sortEvents(validEvents);
			}
		}

		if (
			hadExplicitEvents &&
			hasLiveStartInWindow &&
			!hasMatchingStart(validEvents, lastStartedMs)
		) {
			// Reflect an unrecorded stopped gap before an external restart when samples show one
			const lastBefore = lastSampleStrictlyBefore(sortedSamples, lastStartedMs);
			if (lastBefore !== undefined && lastStartedMs - lastBefore > gapThreshold) {
				const hasDownEventInGap = validEvents.some(
					(ev) =>
						ev.tsMs > lastBefore && ev.tsMs <= lastStartedMs && eventToState(ev.kind) !== 'online'
				);
				if (!hasDownEventInGap) {
					validEvents.push({
						tsMs: Math.min(lastBefore + sampleBucketMs, lastStartedMs),
						kind: 'stop',
						synthetic: true
					});
				}
			}

			validEvents.push({
				tsMs: lastStartedMs,
				kind: 'start',
				synthetic: true
			});
			sortEvents(validEvents);
		}

		const beforeStart = validEvents.filter((e) => e.tsMs <= effectiveStartMs);
		const inWindow = validEvents.filter((e) => e.tsMs > effectiveStartMs);

		if (!hadExplicitEvents && hasLiveStartInWindow) {
			// Docker only knows the latest start. Keep earlier sample clusters intact.
			const earlier = sortedSamples.filter((t) => t < lastStartedMs);
			rawSegments.push(
				...buildFromSamples(effectiveStartMs, lastStartedMs, earlier, sampleBucketMs, 'stopped')
			);
			if (earlier.length > 0) restarts += 1;
			if (lastStartedMs < toMs) {
				rawSegments.push(
					...buildFromSamples(
						lastStartedMs,
						toMs,
						[lastStartedMs, ...sortedSamples.filter((t) => t > lastStartedMs)],
						sampleBucketMs,
						currentStatus
					)
				);
			}
		} else if (!hadExplicitEvents && sortedSamples.length > 0) {
			rawSegments.push(
				...buildFromSamples(effectiveStartMs, toMs, sortedSamples, sampleBucketMs, currentStatus)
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
				const firstEv = inWindow[0];
				if (
					firstEv.kind === 'stop' ||
					firstEv.kind === 'pause' ||
					firstEv.kind === 'crash' ||
					firstEv.kind === 'oom'
				) {
					initialState = 'online';
				} else if (firstEv.kind === 'wake') {
					initialState = 'sleeping';
				} else if (
					firstEv.kind === 'start' &&
					sortedSamples.length > 0 &&
					sortedSamples[0] < firstEv.tsMs &&
					sortedSamples[0] - effectiveStartMs <= gapThreshold
				) {
					initialState = 'online';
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

			if (cursor < toMs) {
				const samplesInTail = sortedSamples.filter((t) => t >= cursor && t <= toMs);

				if (state === 'online' && currentStatus !== 'online') {
					// Reconcile unrecorded external stop/pause/crash using trailing samples
					if (samplesInTail.length > 0) {
						const lastSample = samplesInTail[samplesInTail.length - 1];
						const cutoffMs = Math.min(lastSample + sampleBucketMs, toMs);
						rawSegments.push({ state: 'online', startMs: cursor, endMs: cutoffMs, reason });
						if (cutoffMs < toMs) {
							rawSegments.push({ state: currentStatus, startMs: cutoffMs, endMs: toMs });
						}
					} else {
						rawSegments.push({ state: currentStatus, startMs: cursor, endMs: toMs });
					}
				} else if (state === 'crash' && currentStatus === 'online') {
					// Recover from delayed/unmatched crash when live status and later samples confirm online
					const samplesAfter = sortedSamples.filter((t) => t > cursor && t <= toMs);
					if (
						samplesAfter.length > 0 &&
						samplesAfter[samplesAfter.length - 1] >= cursor + sampleBucketMs
					) {
						const recoveryMs = samplesAfter[0];
						rawSegments.push({ state: 'crash', startMs: cursor, endMs: recoveryMs, reason });
						rawSegments.push({ state: 'online', startMs: recoveryMs, endMs: toMs });
						restarts += 1;
					} else {
						rawSegments.push({ state, startMs: cursor, endMs: toMs, reason });
					}
				} else if (state === 'stopped' && currentStatus === 'online' && samplesInTail.length > 0) {
					rawSegments.push(
						...buildFromSamples(cursor, toMs, samplesInTail, sampleBucketMs, currentStatus)
					);
					if (seenOnline) {
						restarts += 1;
					}
				} else {
					rawSegments.push({ state, startMs: cursor, endMs: toMs, reason });
				}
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
