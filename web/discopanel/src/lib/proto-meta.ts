// Reads enum display metadata from proto descriptors
import { getOption, hasOption } from '@bufbuild/protobuf';
import type { DescEnum } from '@bufbuild/protobuf';
import { value as valueOption } from '$lib/proto/discopanel/options/v1/options_pb';

interface ValueMeta {
	name: string;
	label: string;
	desc: string;
}

const cache = new Map<DescEnum, Map<number, ValueMeta>>();

function metaFor(desc: DescEnum): Map<number, ValueMeta> {
	let table = cache.get(desc);
	if (table) return table;
	table = new Map();
	for (const v of desc.values) {
		const meta: ValueMeta = { name: v.localName.toLowerCase(), label: '', desc: '' };
		meta.label = meta.name;
		if (hasOption(v, valueOption)) {
			const ext = getOption(v, valueOption);
			if (ext.name) {
				meta.name = ext.name;
				meta.label = ext.name;
			}
			if (ext.label) meta.label = ext.label;
			meta.desc = ext.desc;
		}
		table.set(v.number, meta);
	}
	cache.set(desc, table);
	return table;
}

export function enumName(desc: DescEnum, value: number): string {
	return metaFor(desc).get(value)?.name ?? '';
}

export function enumLabel(desc: DescEnum, value: number): string {
	return metaFor(desc).get(value)?.label ?? '';
}

// Returns enum label with fallback for unknown values
export function enumLabelOr(desc: DescEnum, value: number, fallback = 0): string {
	return enumLabel(desc, value) || enumLabel(desc, fallback);
}

export function enumDesc(desc: DescEnum, value: number): string {
	return metaFor(desc).get(value)?.desc ?? '';
}
