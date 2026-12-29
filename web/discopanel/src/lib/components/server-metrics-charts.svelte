<script lang="ts">
	import { onMount, onDestroy, untrack } from 'svelte';
	import { timestampFromDate, timestampDate } from '@bufbuild/protobuf/wkt';
	import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
	import { wsClient } from '$lib/stores/websocket.svelte';
	import { Button } from '$lib/components/ui/button';
	import { Skeleton } from '$lib/components/ui/skeleton';
	import MetricsChart from '$lib/components/metrics-chart.svelte';
	import type { Server, MetricsSample, ServerAction } from '$lib/proto/discopanel/v1/storage_pb';
	import { ServerActionKind, ServerStatus } from '$lib/proto/discopanel/v1/storage_pb';
	import { createUptimeRefresh } from '$lib/utils/uptime-refresh';
	import { formatDuration, timestampToDate } from '$lib/utils/time';
	import {
		buildAvailabilityTimeline,
		type AvailabilitySegment,
		type AvailabilityState,
		type LifecycleEvent,
		type LifecycleEventKind
	} from '$lib/utils/uptime-timeline';

	let { server }: { server: Server } = $props();

	const ranges = [
		{ key: '1h', label: '1H', hours: 1 },
		{ key: '6h', label: '6H', hours: 6 },
		{ key: '24h', label: '24H', hours: 24 },
		{ key: '7d', label: '7D', hours: 168 }
	] as const;

	let range = $state<(typeof ranges)[number]>(ranges[0]);
	let samples = $state<MetricsSample[]>([]);
	let sampleResolutionSec = $state(30);
	let lifecycleEvents = $state<LifecycleEvent[]>([]);
	let rangeFrom = $state(new Date());
	let rangeTo = $state(new Date());
	let loading = $state(true);
	let hoveredSegment = $state<AvailabilitySegment | null>(null);
	let unsubscribeMetrics: (() => void) | null = null;

	// Ingest filters out samples without timestamps
	function sampleTs(s: MetricsSample): Date {
		return timestampDate(s.timestamp!);
	}

	function mapServerStatus(status: ServerStatus): AvailabilityState {
		switch (status) {
			case ServerStatus.RUNNING:
			case ServerStatus.UNHEALTHY:
			case ServerStatus.STARTING:
			case ServerStatus.STOPPING:
				return 'online';
			case ServerStatus.PAUSED:
				return 'sleeping';
			case ServerStatus.ERROR:
				return 'crash';
			default:
				return 'stopped';
		}
	}

	function mapLifecycleEvents(actions: ServerAction[]): LifecycleEvent[] {
		const out: LifecycleEvent[] = [];
		for (const a of actions) {
			if (!a.timestamp) continue;
			const tsMs = timestampDate(a.timestamp).getTime();
			const hasError = Boolean(a.attrs?.error);
			let kind: LifecycleEventKind | null = null;
			switch (a.kind) {
				case ServerActionKind.SERVER_CREATE:
					kind = 'create';
					break;
				case ServerActionKind.SERVER_START:
					kind = hasError ? 'start_failed' : 'start';
					break;
				case ServerActionKind.SERVER_STOP:
					if (!hasError) kind = 'stop';
					break;
				case ServerActionKind.SERVER_PAUSE:
					kind = 'pause';
					break;
				case ServerActionKind.SERVER_WAKE:
					kind = 'wake';
					break;
				case ServerActionKind.SERVER_CRASH:
					kind = 'crash';
					break;
				case ServerActionKind.SERVER_OOM:
					kind = 'oom';
					break;
				case ServerActionKind.SERVER_BOOT_FAILED:
					kind = 'boot_failed';
					break;
				case ServerActionKind.CONTAINER_REMOVE:
					kind = 'remove';
					break;
			}
			const exitedAtRaw = a.attrs?.exited_at_ms ? Number(a.attrs.exited_at_ms) : Number.NaN;
			const occurredAtMs =
				Number.isFinite(exitedAtRaw) && exitedAtRaw > 0 && exitedAtRaw <= tsMs
					? exitedAtRaw
					: undefined;
			if (kind) out.push({ tsMs, occurredAtMs, kind, message: a.message || undefined });
		}
		return out;
	}

	function segmentBarClass(state: AvailabilityState): string {
		switch (state) {
			case 'online':
				return 'bg-status-ok';
			case 'sleeping':
				return 'bg-status-sleep';
			case 'crash':
				return 'bg-status-danger';
			case 'stopped':
				return 'bg-muted-foreground/30';
			case 'nodata':
				return 'bg-muted/60';
		}
	}

	function segmentStateLabel(state: AvailabilityState): string {
		switch (state) {
			case 'online':
				return 'Online';
			case 'sleeping':
				return 'Sleeping';
			case 'crash':
				return 'Crash / OOM';
			case 'stopped':
				return 'Stopped';
			case 'nodata':
				return 'Not created yet';
		}
	}

	function uptimeToneClass(pct: number): string {
		if (pct >= 98) return 'text-status-ok';
		if (pct >= 90) return 'text-status-busy';
		if (pct >= 75) return 'text-status-warn';
		return 'text-status-danger';
	}

	function formatIntervalBound(ms: number): string {
		const d = new Date(ms);
		if (range.hours > 24) {
			return d.toLocaleString(undefined, {
				month: 'short',
				day: 'numeric',
				hour: '2-digit',
				minute: '2-digit'
			});
		}
		return d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
	}

	function formatSegmentSummary(seg: AvailabilitySegment): string {
		const span = `${formatIntervalBound(seg.startMs)} - ${formatIntervalBound(seg.endMs)}`;
		const label = segmentStateLabel(seg.state);
		const dur = formatDuration(seg.durationMs);
		const reason = seg.reason && seg.state === 'crash' ? ` · ${seg.reason}` : '';
		return `${span} · ${label} (${dur})${reason}`;
	}

	let refreshEvents: ReturnType<typeof createUptimeRefresh> | undefined;

	function advanceWindow(nowMs: number) {
		rangeTo = new Date(nowMs);
		const cutoff = nowMs - range.hours * 60 * 60 * 1000;
		rangeFrom = new Date(cutoff);
		samples = samples.filter((s) => sampleTs(s).getTime() >= cutoff);
	}

	// Show tick charts once tick data arrives
	let tickCapable = $derived(
		server.tps > 0 || server.mspt > 0 || samples.some((s) => s.tps > 0 || s.mspt > 0)
	);

	// Show heap chart once agent reports JVM heap
	let heapCapable = $derived(
		(server.agentConnected && server.heapUsedMb > 0) || samples.some((s) => s.heapUsedMb > 0)
	);

	let availability = $derived(
		buildAvailabilityTimeline({
			fromMs: rangeFrom.getTime(),
			toMs: rangeTo.getTime(),
			events: lifecycleEvents,
			sampleTimestampsMs: samples.map((s) => sampleTs(s).getTime()),
			sampleBucketMs: sampleResolutionSec * 1000,
			currentStatus: mapServerStatus(server.status),
			lastStartedMs: timestampToDate(server.lastStarted)?.getTime() ?? null,
			createdAtMs: timestampToDate(server.createdAt)?.getTime() ?? null
		})
	);

	let historyRequest = 0;
	async function loadHistory() {
		const request = ++historyRequest;
		loading = true;
		hoveredSegment = null;
		try {
			const to = new Date();
			const from = new Date(to.getTime() - range.hours * 60 * 60 * 1000);
			rangeFrom = from;
			rangeTo = to;
			const response = await rpcClient.server.getServerMetricsHistory(
				{
					id: server.id,
					from: timestampFromDate(from),
					to: timestampFromDate(to),
					resolution: 0
				},
				silentCallOptions
			);
			if (request !== historyRequest) return;
			samples = response.samples.filter((s) => s.timestamp !== undefined);
			sampleResolutionSec = response.resolution > 0 ? response.resolution : 30;
		} catch (error) {
			console.error('Failed to load metrics history:', error);
		} finally {
			if (request === historyRequest) loading = false;
		}
	}

	function selectRange(r: (typeof ranges)[number]) {
		if (range.key === r.key) return;
		range = r;
		loadHistory();
	}

	function appendLive(serverId: string, sample: MetricsSample) {
		if (serverId !== server.id) return;
		if (!sample.timestamp) return;
		advanceWindow(Math.max(Date.now(), sampleTs(sample).getTime()));
		samples.push(sample);
	}

	// Each subscription owns its action cursor and timer.
	let subscribedId = '';
	let lastStatus: ServerStatus | undefined;
	$effect(() => {
		const id = server.id;
		if (id === subscribedId) return;
		refreshEvents?.dispose();
		if (subscribedId) wsClient.unsubscribeMetrics(subscribedId);
		subscribedId = id;
		lastStatus = server.status;
		samples = [];
		lifecycleEvents = [];
		hoveredSegment = null;
		refreshEvents = createUptimeRefresh(
			async (afterId) =>
				(await rpcClient.server.getServerActions({ id, afterId }, silentCallOptions)).actions,
			(page) => {
				lifecycleEvents = [...lifecycleEvents, ...mapLifecycleEvents(page)].slice(-2000);
			},
			advanceWindow
		);
		untrack(() => refreshEvents?.refresh());
		loadHistory();
		wsClient.subscribeMetrics(server.id);
	});

	// Refresh lifecycle events when server state changes while viewing Overview
	$effect(() => {
		const status = server.status;
		if (lastStatus !== status && server.id === subscribedId) {
			untrack(() => refreshEvents?.refresh());
		}
		lastStatus = status;
	});

	onMount(() => {
		unsubscribeMetrics = wsClient.onMetrics(appendLive);
	});

	onDestroy(() => {
		refreshEvents?.dispose();
		unsubscribeMetrics?.();
		if (subscribedId) wsClient.unsubscribeMetrics(subscribedId);
	});

	function formatMemory(v: number): string {
		return v >= 1024 ? `${(v / 1024).toFixed(1)}G` : `${Math.round(v)}M`;
	}

	let tpsPoints = $derived(samples.map((s) => ({ ts: sampleTs(s), value: s.tps })));
	let msptPoints = $derived(samples.map((s) => ({ ts: sampleTs(s), value: s.mspt })));
	let playerPoints = $derived(samples.map((s) => ({ ts: sampleTs(s), value: s.players })));
	// Normalize per-core CPU usage to total host percentage
	let cpuCores = $derived(server.cpuCores > 0 ? server.cpuCores : 1);
	let cpuPoints = $derived(
		samples.map((s) => ({ ts: sampleTs(s), value: s.cpuPercent / cpuCores }))
	);
	let memoryPoints = $derived(samples.map((s) => ({ ts: sampleTs(s), value: s.memoryMb })));
	let heapPoints = $derived(samples.map((s) => ({ ts: sampleTs(s), value: s.heapUsedMb })));
</script>

<div class="overflow-hidden rounded-xl border bg-card">
	<div class="p-4 sm:p-5">
		<div class="mb-4 flex items-center justify-between">
			<div>
				<h3 class="stat-label">Metrics</h3>
				<p class="mt-0.5 text-xs text-muted-foreground">
					Sampled every 30 seconds while the server runs
				</p>
			</div>
			<div class="flex gap-1">
				{#each ranges as r (r.key)}
					<Button
						variant={range.key === r.key ? 'secondary' : 'ghost'}
						size="sm"
						class="h-7 px-2 text-xs"
						onclick={() => selectRange(r)}
					>
						{r.label}
					</Button>
				{/each}
			</div>
		</div>

		{#if !loading && availability.segments.length > 0}
			<div class="mb-4 rounded-lg border bg-muted/20 p-3">
				<div class="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1">
					<span class="stat-label">Uptime &amp; Events</span>
					<div class="flex flex-wrap items-baseline gap-x-2 gap-y-0.5 text-xs">
						{#if availability.uptimePercent !== null}
							<span class="tabular font-semibold {uptimeToneClass(availability.uptimePercent)}">
								{availability.uptimePercent.toFixed(1)}% uptime
							</span>
						{:else}
							<span class="tabular font-semibold text-muted-foreground">--</span>
						{/if}
						<span class="tabular text-muted-foreground">
							{formatDuration(availability.onlineMs)} online
							{#if availability.sleepingMs > 0}
								· {formatDuration(availability.sleepingMs)} sleeping
							{/if}
							· {availability.restarts}
							{availability.restarts === 1 ? 'restart' : 'restarts'}
							{#if availability.crashes > 0}
								· <span class="text-status-danger"
									>{availability.crashes}
									{availability.crashes === 1 ? 'crash' : 'crashes'}</span
								>
							{/if}
						</span>
					</div>
				</div>

				<div
					class="mt-2 flex h-3.5 w-full gap-0.5 overflow-hidden rounded"
					role="list"
					aria-label="Server availability timeline"
					onmouseleave={() => (hoveredSegment = null)}
				>
					{#each availability.segments as seg (`${seg.startMs}-${seg.state}`)}
						<button
							type="button"
							role="listitem"
							class="h-full rounded-[2px] transition-opacity hover:opacity-80 focus-visible:ring-1 focus-visible:ring-ring focus-visible:outline-none {segmentBarClass(
								seg.state
							)}"
							style="flex-grow: {seg.percent}; flex-basis: 0%; min-width: {seg.state === 'crash'
								? '4px'
								: '2px'}"
							title={formatSegmentSummary(seg)}
							aria-label={formatSegmentSummary(seg)}
							onmouseenter={() => (hoveredSegment = seg)}
							onfocus={() => (hoveredSegment = seg)}
							onblur={() => (hoveredSegment = null)}
						></button>
					{/each}
				</div>

				<div
					class="mt-2 flex flex-wrap items-center justify-between gap-x-3 gap-y-1 text-[11px] text-muted-foreground"
				>
					<div class="flex flex-wrap items-center gap-x-3 gap-y-1">
						<span class="inline-flex items-center gap-1.5">
							<span class="size-2 rounded-[2px] bg-status-ok"></span>
							Online
						</span>
						<span class="inline-flex items-center gap-1.5">
							<span class="size-2 rounded-[2px] bg-status-sleep"></span>
							Sleeping
						</span>
						<span class="inline-flex items-center gap-1.5">
							<span class="size-2 rounded-[2px] bg-muted-foreground/30"></span>
							Stopped
						</span>
						<span class="inline-flex items-center gap-1.5">
							<span class="size-2 rounded-[2px] bg-status-danger"></span>
							Crash / OOM
						</span>
					</div>
					<span class="tabular truncate {hoveredSegment ? 'text-foreground/90' : ''}">
						{hoveredSegment ? formatSegmentSummary(hoveredSegment) : 'Hover a segment to inspect'}
					</span>
				</div>
			</div>
		{/if}

		{#if loading && samples.length === 0}
			<div class="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-3">
				{#each Array(3) as _, i (i)}
					<Skeleton class="h-40 rounded-lg" />
				{/each}
			</div>
		{:else if samples.length === 0}
			<div class="py-10 text-center text-sm text-muted-foreground">
				No metrics recorded for this range yet. Charts fill in while the server runs.
			</div>
		{:else}
			<div class="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-3">
				{#if tickCapable}
					<MetricsChart
						title="TPS"
						color="var(--metric-tps)"
						points={tpsPoints}
						yDomain={[0, 20]}
						format={(v) => v.toFixed(1)}
					/>
					<MetricsChart
						title="Tick time"
						color="var(--metric-mspt)"
						points={msptPoints}
						format={(v) => v.toFixed(1)}
						unit="ms"
					/>
				{/if}
				<MetricsChart
					title="Players"
					color="var(--metric-players)"
					points={playerPoints}
					format={(v) => Math.round(v).toString()}
				/>
				<MetricsChart
					title={server.cpuCores > 0 ? `CPU (of ${server.cpuCores} cores)` : 'CPU'}
					color="var(--metric-cpu)"
					points={cpuPoints}
					format={(v) => v.toFixed(0)}
					unit="%"
				/>
				{#if heapCapable}
					<MetricsChart
						title="Used"
						color="var(--metric-heap)"
						points={heapPoints}
						format={formatMemory}
					/>
				{/if}
				<MetricsChart
					title={heapCapable ? 'Container' : 'Memory'}
					color="var(--metric-memory)"
					points={memoryPoints}
					format={formatMemory}
				/>
			</div>
		{/if}
	</div>
</div>
