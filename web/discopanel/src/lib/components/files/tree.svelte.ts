import { SvelteSet } from 'svelte/reactivity';
import { rpcClient } from '$lib/api/rpc-client';
import { notify } from '$lib/stores/activity.svelte';
import type { FileInfo } from '$lib/proto/discopanel/v1/file_pb';

// Supported archive file extensions
export const archiveExts = [
	'zip',
	'tar',
	'gz',
	'tgz',
	'rar',
	'7z',
	'bz2',
	'xz',
	'lz',
	'zst',
	'tbz2',
	'txz'
];

export function isArchiveFile(f: FileInfo | null): boolean {
	if (!f || f.isDir) return false;
	const ext = f.name.toLowerCase().split('.').pop() || '';
	return archiveExts.includes(ext);
}

export function fileDepth(file: FileInfo): number {
	return file.path.split('/').length - 1;
}

export interface FlattenOptions {
	expanded?: { has(path: string): boolean };
	filter?: string;
	dirsOnly?: boolean;
}

// Flatten visible tree rows for rendering
export function flattenTree(files: FileInfo[], opts: FlattenOptions = {}): FileInfo[] {
	const filter = opts.filter?.toLowerCase() ?? '';
	const result: FileInfo[] = [];
	function walk(items: FileInfo[]) {
		for (const item of items) {
			if (opts.dirsOnly && !item.isDir) continue;
			if (filter) {
				if (item.name.toLowerCase().includes(filter)) result.push(item);
				if (item.isDir && item.children) walk(item.children);
			} else {
				result.push(item);
				if (item.isDir && item.children && opts.expanded?.has(item.path)) {
					walk(item.children);
				}
			}
		}
	}
	walk(files);
	return result;
}

export function findFile(files: FileInfo[], path: string): FileInfo | undefined {
	for (const item of files) {
		if (item.path === path) return item;
		if (item.isDir && item.children) {
			const hit = findFile(item.children, path);
			if (hit) return hit;
		}
	}
	return undefined;
}

// Collect tree entries matching the given paths
export function collectFiles(files: FileInfo[], paths: { has(path: string): boolean }): FileInfo[] {
	const result: FileInfo[] = [];
	function walk(items: FileInfo[]) {
		for (const item of items) {
			if (paths.has(item.path)) result.push(item);
			if (item.isDir && item.children) walk(item.children);
		}
	}
	walk(files);
	return result;
}

// Reactive file tree and directory expansion state
export class FileTreeState {
	serverId = $state('');
	files = $state<FileInfo[]>([]);
	loading = $state(true);
	expanded = new SvelteSet<string>();

	constructor(serverId = '') {
		this.serverId = serverId;
	}

	load = async () => {
		try {
			this.loading = true;
			const response = await rpcClient.file.listFiles({
				serverId: this.serverId,
				path: '',
				tree: true
			});
			this.files = response.files;
		} catch {
			notify.error('Failed to load files');
		} finally {
			this.loading = false;
		}
	};

	reset = (serverId: string) => {
		this.serverId = serverId;
		this.files = [];
		this.loading = true;
		this.expanded.clear();
	};

	toggle = (path: string) => {
		if (this.expanded.has(path)) {
			this.expanded.delete(path);
		} else {
			this.expanded.add(path);
		}
	};
}
