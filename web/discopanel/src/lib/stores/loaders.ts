import { derived, readable } from 'svelte/store';
import { rpcClient } from '$lib/api/rpc-client';
import type { ModLoaderInfo } from '$lib/proto/discopanel/v1/minecraft_pb';
import type { ModLoader } from '$lib/proto/discopanel/v1/storage_pb';

let cache: Promise<ModLoaderInfo[]> | null = null;

// Fetches and caches mod loader metadata once per session
export function loadModLoaders(): Promise<ModLoaderInfo[]> {
	cache ??= rpcClient.minecraft
		.getModLoaders({})
		.then((r) => r.modloaders)
		.catch((error) => {
			cache = null;
			throw error;
		});
	return cache;
}

const modLoaderInfos = readable<ModLoaderInfo[]>([], (set) => {
	loadModLoaders()
		.then(set)
		.catch(() => {});
});

export const loaderInfo = derived(
	modLoaderInfos,
	(infos) => (loader: ModLoader) => infos.find((info) => info.loader === loader)
);

export const loaderDisplayName = derived(
	loaderInfo,
	(info) => (loader: ModLoader) => info(loader)?.displayName ?? ''
);
