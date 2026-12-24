// Browsable root definitions for the path picker
import { rpcClient } from '$lib/api/rpc-client';

// Browsable root config and emitted path prefix
export interface PickerRoot {
	id: string;
	label: string;
	context: string;
	backend: 'server' | 'host' | 'container';
	serverId?: string;
	moduleId?: string;
	resolvedPath?: string;
	emitBase?: string;
}

// Static roots or lazy loader called on open
export type RootsInput = PickerRoot[] | (() => Promise<PickerRoot[]>);

// Server data root emitting relative paths
export function serverDataRoot(
	serverId: string,
	opts: { emitBase?: string; context?: string } = {}
): PickerRoot {
	return {
		id: 'server-data',
		label: 'Server data',
		context: opts.context ?? 'relative to the server directory',
		backend: 'server',
		serverId,
		emitBase: opts.emitBase
	};
}

// Root for browsing inside a container filesystem
export function containerRoot(opts: { serverId?: string; moduleId?: string }): PickerRoot {
	return {
		id: 'container',
		label: 'Container filesystem',
		context: 'absolute path inside the container',
		backend: 'container',
		serverId: opts.serverId,
		moduleId: opts.moduleId,
		resolvedPath: '/'
	};
}

// Volume source roots anchored to server path aliases
export async function volumeSourceRoots(opts: {
	serverId?: string;
	moduleId?: string;
}): Promise<PickerRoot[]> {
	const roots: PickerRoot[] = [];
	let resolved: Record<string, string> = {};
	try {
		const res = await rpcClient.module.getResolvedAliases({
			serverId: opts.serverId,
			moduleId: opts.moduleId
		});
		resolved = res.aliases;
	} catch {
		// Continue with host root if aliases fail to load
	}

	if (opts.serverId) {
		roots.push({
			id: 'server-data',
			label: 'Server data',
			context: '{{server.data_path}}',
			backend: 'server',
			serverId: opts.serverId,
			emitBase: '{{server.data_path}}'
		});
	}

	const hostAliases: [string, string][] = [
		['{{module.data_path}}', 'Module data'],
		['{{config.storage.data_dir}}', 'Panel data'],
		['{{config.storage.backup_dir}}', 'Panel backups']
	];
	for (const [alias, label] of hostAliases) {
		const path = resolved[alias];
		if (path) {
			roots.push({
				id: alias,
				label,
				context: alias,
				backend: 'host',
				resolvedPath: path,
				emitBase: alias
			});
		}
	}

	roots.push({
		id: 'host',
		label: 'Host filesystem',
		context: 'absolute host path, admin only',
		backend: 'host',
		resolvedPath: '/'
	});
	return roots;
}
