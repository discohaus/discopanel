import { mirrorScheme } from '$lib/hostname';
import type { Module } from '$lib/proto/discopanel/v1/storage_pb';

// Placeholders that expand once per routed hostname
const HOST_ALIASES = ['{{host.hostname}}', '{{server.proxy_hostnames}}'];

// Extracts the port name from a module port alias
const PORT_ALIAS = /\{\{module\.ports\.([^.}]+)\./;

function resolveAliases(input: string, vals: Record<string, string>): string {
	return input.replace(/\{\{[^}]+\}\}/g, (match) => vals[match] ?? match);
}

// Resolves URL templates and expands per routed hostname
export function moduleUrls(input: string, module: Module, vals: Record<string, string>): string[] {
	const portName = PORT_ALIAS.exec(input)?.[1];
	const port = module.ports.find((p) => p.name === portName);
	// Prefer port hostnames over server proxy hostnames
	const hostnames =
		port && port.hostnames.length > 0 ? port.hostnames : (module.serverProxyHostnames ?? []);
	const hostAlias = HOST_ALIASES.find((alias) => input.includes(alias));
	if (hostAlias && hostnames.length > 0) {
		return hostnames.map((name) =>
			mirrorScheme(resolveAliases(input.replaceAll(hostAlias, name), vals))
		);
	}
	return [mirrorScheme(resolveAliases(input, vals))];
}
