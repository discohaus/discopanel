export interface MinecraftVersionOption {
	id: string;
	type: string;
}

export type VersionFilterMode = 'releases' | 'all';

const NON_RELEASE_BADGES: Record<string, string> = {
	snapshot: 'snapshot',
	old_beta: 'beta',
	old_alpha: 'alpha'
};

// Returns true when Mojang classifies the version as a stable release
export function isReleaseVersion(version: MinecraftVersionOption): boolean {
	return version.type === 'release';
}

// Returns a short badge label for non-release versions, or null for releases
export function versionTypeBadge(type: string): string | null {
	if (type === 'release' || !type) return null;
	return NON_RELEASE_BADGES[type] ?? type;
}

// Returns true when an initially selected version exists in the catalog as a non-release
export function shouldDefaultToAllVersions(
	versions: readonly MinecraftVersionOption[],
	selectedId: string
): boolean {
	if (!selectedId) return false;
	const selected = versions.find((v) => v.id === selectedId);
	return selected !== undefined && !isReleaseVersion(selected);
}

// Filters versions by release toggle, or searches across all versions when a query is present
export function filterMinecraftVersions<T extends MinecraftVersionOption>(
	versions: readonly T[],
	mode: VersionFilterMode,
	query: string
): T[] {
	const trimmed = query.trim().toLowerCase();
	if (trimmed.length > 0) {
		return versions.filter((v) => {
			if (v.id.toLowerCase().includes(trimmed)) return true;
			const badge = versionTypeBadge(v.type);
			return badge !== null && badge.toLowerCase().includes(trimmed);
		});
	}

	if (mode === 'all') return [...versions];
	return versions.filter(isReleaseVersion);
}
