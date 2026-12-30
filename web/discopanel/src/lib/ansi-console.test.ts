import assert from 'node:assert/strict';
import { test } from 'node:test';

// Node's native TypeScript loader needs the file extension at runtime.
const { renderConsoleLineHtml, themedAnsiConverter }: typeof import('./ansi-console') =
	await import(new URL('./ansi-console.ts', import.meta.url).href);

test('unclosed ANSI color and bold do not carry over to another line', () => {
	const converter = themedAnsiConverter('dark');
	// Exercise direct callers too, without the reset appended by parseMinecraftColors.
	const first = converter.toHtml('\x1b[1;31mred');
	assert.equal(first, '<b><span style="color:#AA0000">red</span></b>');
	assert.equal(converter.toHtml('plain'), 'plain');
	assert.equal(converter.toHtml('\x1b[1;31mred'), first);
});

test('Minecraft colors use the active palette and reset within the line', () => {
	for (const [mode, green] of [
		['light', '#15803D'],
		['dark', '#55FF55']
	]) {
		const converter = themedAnsiConverter(mode);
		assert.equal(
			renderConsoleLineHtml(converter, '§aGreen§r plain'),
			`<span style="color:${green}">Green</span> plain`
		);
	}
});

test('console HTML escapes log content inside and outside formatting', () => {
	const converter = themedAnsiConverter('light');
	assert.equal(
		renderConsoleLineHtml(converter, '<script>alert(1)</script>§c<img src=x onerror=alert(1)>'),
		'&lt;script&gt;alert(1)&lt;/script&gt;<span style="color:#B91C1C">&lt;img src=x onerror=alert(1)&gt;</span>'
	);
});
