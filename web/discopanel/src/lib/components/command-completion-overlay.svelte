<script lang="ts">
	import type { CommandToken } from '$lib/proto/discopanel/v1/server_pb';

	let {
		tokens = [],
		usageHints = [],
		selectedIndex = 0,
		onSelect
	}: {
		tokens: CommandToken[];
		usageHints?: string[];
		selectedIndex: number;
		onSelect: (token: CommandToken) => void;
	} = $props();

	let listRef = $state<HTMLDivElement | null>(null);

	let selectedToken = $derived(
		selectedIndex >= 0 && selectedIndex < tokens.length ? tokens[selectedIndex] : null
	);

	$effect(() => {
		if (listRef && selectedIndex >= 0) {
			const item = listRef.children[selectedIndex] as HTMLElement | undefined;
			if (item) {
				item.scrollIntoView({ block: 'nearest', inline: 'nearest' });
			}
		}
	});

	function handleMouseDown(e: MouseEvent, token: CommandToken) {
		// Prevent input blur before click registers
		e.preventDefault();
		onSelect(token);
	}
</script>

{#if tokens.length > 0 || usageHints.length > 0}
	<div
		class="absolute bottom-full left-0 z-50 mb-1 flex max-w-[min(34rem,calc(100vw-2rem))] min-w-64 flex-col overflow-hidden rounded-lg border border-terminal-foreground/20 bg-terminal/98 font-mono text-xs shadow-2xl backdrop-blur-md"
	>
		{#if usageHints.length > 0}
			<div
				class="flex flex-col gap-0.5 bg-terminal-foreground/6 px-3 py-1.5 text-[11px] text-terminal-foreground/60 select-none {tokens.length >
				0
					? 'border-b border-terminal-foreground/12'
					: ''}"
			>
				{#each usageHints as hint, idx (idx)}
					<div class="truncate font-mono">{hint}</div>
				{/each}
			</div>
		{/if}

		{#if tokens.length > 0}
			<div bind:this={listRef} class="max-h-56 overflow-y-auto py-1">
				{#each tokens as token, index (index)}
					<button
						type="button"
						class="flex w-full items-center justify-between gap-3 px-3 py-1.5 text-left transition-colors hover:bg-terminal-foreground/10 {index ===
						selectedIndex
							? 'bg-terminal-foreground/20 font-bold text-terminal-foreground'
							: 'text-terminal-foreground/90'}"
						onmousedown={(e) => handleMouseDown(e, token)}
					>
						<div class="flex min-w-0 items-center gap-1.5 font-mono">
							<span class="truncate font-mono">{token.text}</span>
							{#if token.isPlayer}
								<img
									src="https://mc-heads.net/avatar/{encodeURIComponent(token.text)}"
									alt={token.text}
									class="size-4 shrink-0 rounded-sm border border-terminal-foreground/10"
									loading="lazy"
								/>
							{/if}
						</div>

						<div class="flex shrink-0 items-center gap-1">
							{#if token.isStatic}
								<span
									class="rounded border border-emerald-500/60 bg-emerald-500/30 px-1.5 py-0.5 text-[10px] font-bold text-emerald-300 shadow-sm"
								>
									value
								</span>
							{:else if token.isArgument}
								<span
									class="rounded border border-amber-500/60 bg-amber-500/30 px-1.5 py-0.5 text-[10px] font-bold text-amber-300 shadow-sm"
								>
									arg
								</span>
							{:else}
								<span
									class="rounded border border-sky-500/60 bg-sky-500/30 px-1.5 py-0.5 text-[10px] font-bold text-sky-300 shadow-sm"
								>
									cmd
								</span>
							{/if}

							{#if token.isOptional}
								<span
									class="rounded border border-purple-500/50 bg-purple-500/25 px-1 py-0.5 text-[10px] font-medium text-purple-300"
								>
									opt
								</span>
							{/if}
						</div>
					</button>
				{/each}
			</div>
		{/if}

		{#if selectedToken?.tooltip}
			<div
				class="border-t border-terminal-foreground/12 bg-terminal-foreground/6 px-3 py-1.5 text-[11px] text-terminal-foreground/75 select-none"
			>
				{selectedToken.tooltip}
			</div>
		{/if}
	</div>
{/if}
