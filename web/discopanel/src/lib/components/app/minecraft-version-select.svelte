<script lang="ts">
	import CheckIcon from '@lucide/svelte/icons/check';
	import ChevronDownIcon from '@lucide/svelte/icons/chevron-down';
	import { Popover, PopoverContent, PopoverTrigger } from '$lib/components/ui/popover';
	import {
		Command,
		CommandInput,
		CommandItem,
		CommandList,
		CommandViewport
	} from '$lib/components/ui/command';
	import { cn } from '$lib/utils';
	import {
		filterMinecraftVersions,
		shouldDefaultToAllVersions,
		versionTypeBadge,
		type MinecraftVersionOption,
		type VersionFilterMode
	} from '$lib/utils/minecraft-versions';

	interface Props {
		versions: readonly MinecraftVersionOption[];
		value?: string;
		onValueChange?: (value: string) => void;
		latestVersion?: string;
		allowAny?: boolean;
		anyLabel?: string;
		placeholder?: string;
		id?: string;
		disabled?: boolean;
		size?: 'sm' | 'default';
		align?: 'start' | 'center' | 'end';
		class?: string;
	}

	const ANY_ITEM_VALUE = '__any_version__';

	let {
		versions,
		value = $bindable(''),
		onValueChange,
		latestVersion = '',
		allowAny = false,
		anyLabel = 'Any version',
		placeholder = 'Select a version',
		id,
		disabled = false,
		size = 'default',
		align = 'start',
		class: className
	}: Props = $props();

	let open = $state(false);
	let searchQuery = $state('');
	let filterMode = $state<VersionFilterMode>('releases');
	let userToggled = $state(false);
	let highlightedValue = $state('');
	let searchInputRef = $state<HTMLInputElement | null>(null);

	// Auto-start in All mode when an existing non-release version is selected
	$effect(() => {
		if (!userToggled) {
			filterMode = shouldDefaultToAllVersions(versions, value) ? 'all' : 'releases';
		}
	});

	let trimmedQuery = $derived(searchQuery.trim().toLowerCase());
	let isSearching = $derived(trimmedQuery.length > 0);
	let filteredVersions = $derived(filterMinecraftVersions(versions, filterMode, searchQuery));
	let showAnyOption = $derived(
		allowAny && (!isSearching || anyLabel.toLowerCase().includes(trimmedQuery))
	);
	let isEmpty = $derived(!showAnyOption && filteredVersions.length === 0);

	function defaultHighlightedValue(): string {
		if (value && filteredVersions.some((v) => v.id === value)) {
			return value;
		}
		if (showAnyOption) {
			return ANY_ITEM_VALUE;
		}
		return filteredVersions[0]?.id ?? '';
	}

	// Keep the active option valid when the popover opens or visible versions change
	$effect(() => {
		if (!open) return;
		const hasCurrent =
			(showAnyOption && highlightedValue === ANY_ITEM_VALUE) ||
			filteredVersions.some((v) => v.id === highlightedValue);
		if (!hasCurrent) {
			highlightedValue = defaultHighlightedValue();
		}
	});

	let triggerLabel = $derived.by(() => {
		if (value) {
			return latestVersion && value === latestVersion ? `${value} (latest)` : value;
		}
		return allowAny ? anyLabel : placeholder;
	});
	let showingPlaceholder = $derived(!value && !allowAny);

	function handleOpenChange(nextOpen: boolean) {
		open = nextOpen;
		if (nextOpen) {
			highlightedValue = defaultHighlightedValue();
		} else {
			searchQuery = '';
		}
	}

	function setFilterMode(mode: VersionFilterMode) {
		filterMode = mode;
		userToggled = true;
		searchInputRef?.focus();
	}

	function selectVersion(nextValue: string) {
		value = nextValue;
		onValueChange?.(nextValue);
		open = false;
		searchQuery = '';
	}
</script>

<Popover {open} onOpenChange={handleOpenChange}>
	<PopoverTrigger
		{id}
		type="button"
		role="combobox"
		aria-expanded={open}
		{disabled}
		data-slot="select-trigger"
		data-size={size}
		data-placeholder={showingPlaceholder ? '' : undefined}
		class={cn(
			"flex w-fit items-center justify-between gap-2 rounded-md border border-input bg-transparent px-3 py-2 text-sm whitespace-nowrap shadow-xs transition-[color,box-shadow] outline-none select-none focus-visible:border-ring focus-visible:ring-[3px] focus-visible:ring-ring/50 disabled:cursor-not-allowed disabled:opacity-50 aria-invalid:border-destructive aria-invalid:ring-destructive/20 data-[placeholder]:text-muted-foreground data-[size=default]:h-9 data-[size=sm]:h-8 dark:bg-input/30 dark:hover:bg-input/50 dark:aria-invalid:ring-destructive/40 [&_svg]:pointer-events-none [&_svg]:shrink-0 [&_svg:not([class*='size-'])]:size-4 [&_svg:not([class*='text-'])]:text-muted-foreground",
			className
		)}
	>
		<span class="truncate">{triggerLabel}</span>
		<ChevronDownIcon class="size-4 opacity-50" />
	</PopoverTrigger>

	<PopoverContent
		{align}
		class="w-(--bits-popover-anchor-width) min-w-60 p-0"
		onOpenAutoFocus={(event) => {
			event.preventDefault();
			searchInputRef?.focus();
		}}
	>
		<div class="border-b p-1.5">
			<div
				role="group"
				aria-label="Version filter"
				class="grid grid-cols-2 rounded-md bg-muted p-0.5 text-xs"
			>
				<button
					type="button"
					aria-pressed={filterMode === 'releases'}
					class={cn(
						'rounded-sm px-2 py-1 font-medium transition-colors',
						filterMode === 'releases'
							? 'bg-background text-foreground shadow-xs'
							: 'text-muted-foreground hover:text-foreground'
					)}
					onclick={() => setFilterMode('releases')}
				>
					Releases
				</button>
				<button
					type="button"
					aria-pressed={filterMode === 'all'}
					class={cn(
						'rounded-sm px-2 py-1 font-medium transition-colors',
						filterMode === 'all'
							? 'bg-background text-foreground shadow-xs'
							: 'text-muted-foreground hover:text-foreground'
					)}
					onclick={() => setFilterMode('all')}
				>
					All
				</button>
			</div>
		</div>

		<Command label="Minecraft versions" bind:value={highlightedValue} shouldFilter={false}>
			<CommandInput
				bind:ref={searchInputRef}
				bind:value={searchQuery}
				placeholder="Search versions..."
				class="h-8 text-xs"
			/>
			{#if isSearching && filterMode === 'releases'}
				<div class="border-b px-3 py-1 text-[11px] text-muted-foreground">
					Searching all versions
				</div>
			{/if}
			<CommandList aria-label="Minecraft versions">
				<CommandViewport class="p-1">
					{#if showAnyOption}
						<CommandItem
							value={ANY_ITEM_VALUE}
							onSelect={() => selectVersion('')}
							class="justify-between pr-2"
						>
							<span class="truncate">{anyLabel}</span>
							{#if value === ''}
								<CheckIcon class="size-4 shrink-0" />
							{/if}
						</CommandItem>
					{/if}

					{#each filteredVersions as version (version.id)}
						{@const badge = versionTypeBadge(version.type)}
						{@const isSelected = value === version.id}
						<CommandItem
							value={version.id}
							onSelect={() => selectVersion(version.id)}
							class="justify-between gap-2 pr-2"
						>
							<span class="truncate">
								{version.id}{#if latestVersion && version.id === latestVersion}<span
										class="ml-1 text-muted-foreground">(latest)</span
									>{/if}
							</span>
							<span class="flex shrink-0 items-center gap-1.5">
								{#if badge}
									<span
										class="rounded bg-muted px-1.5 py-0.5 text-[10px] leading-none font-medium text-muted-foreground"
									>
										{badge}
									</span>
								{/if}
								<span class="flex size-4 items-center justify-center">
									{#if isSelected}
										<CheckIcon class="size-4" />
									{/if}
								</span>
							</span>
						</CommandItem>
					{/each}

					{#if isEmpty}
						<div class="py-6 text-center text-sm text-muted-foreground">No matching versions</div>
					{/if}
				</CommandViewport>
			</CommandList>
		</Command>
	</PopoverContent>
</Popover>
