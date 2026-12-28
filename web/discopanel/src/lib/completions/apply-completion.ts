export interface CompletionToken {
	text: string;
	isOptional?: boolean;
	isArgument?: boolean;
	isStatic?: boolean;
	isPlayer?: boolean;
	tooltip?: string;
}

export interface CompletionSnapshot<TToken extends CompletionToken = CompletionToken> {
	command: string;
	cursor: number;
	tokens: TToken[];
	usageHints: string[];
	replaceStart: number;
	replaceEnd: number;
}

export interface AppliedCompletion {
	command: string;
	cursor: number;
}

export function clampCursor(command: string, cursor: number): number {
	return Math.max(0, Math.min(cursor, command.length));
}

// Tracks unclosed [...] or {...} outside quotes (selectors, item components, NBT)
export function hasUnclosedDelimiter(text: string): boolean {
	let brackets = 0;
	let braces = 0;
	let quote: string | null = null;
	let escaped = false;
	for (let i = 0; i < text.length; i++) {
		const ch = text[i];
		if (escaped) {
			escaped = false;
			continue;
		}
		if (quote) {
			if (ch === '\\') escaped = true;
			else if (ch === quote) quote = null;
			continue;
		}
		if (ch === '"' || ch === "'") quote = ch;
		else if (ch === '[') brackets++;
		else if (ch === ']' && brackets > 0) brackets--;
		else if (ch === '{') braces++;
		else if (ch === '}' && braces > 0) braces--;
	}
	return brackets > 0 || braces > 0;
}

const CONTINUATION_SUFFIX_RE = /[[{=,:!#/]$/;

export function applyCompletion<TToken extends Pick<CompletionToken, 'text'>>(
	command: string,
	cursor: number,
	snapshot: Pick<CompletionSnapshot, 'command' | 'cursor' | 'replaceStart' | 'replaceEnd'>,
	token: TToken
): AppliedCompletion | null {
	const clampedCursor = clampCursor(command, cursor);
	// Guard against stale snapshots from earlier input or cursor positions
	if (snapshot.command !== command || snapshot.cursor !== clampedCursor) {
		return null;
	}

	const start = Math.max(0, Math.min(snapshot.replaceStart, command.length));
	const end = Math.max(start, Math.min(snapshot.replaceEnd, command.length));
	const before = command.slice(0, start);
	const after = command.slice(end);
	const inserted = token.text;

	const nextBeforeSpace = before + inserted;
	const insideUnclosed = hasUnclosedDelimiter(nextBeforeSpace);
	const endsWithContinuation = CONTINUATION_SUFFIX_RE.test(inserted);
	const alreadyHasSpace = after.startsWith(' ');
	const suffix = !insideUnclosed && !endsWithContinuation && !alreadyHasSpace ? ' ' : '';

	return {
		command: nextBeforeSpace + suffix + after,
		cursor: nextBeforeSpace.length + suffix.length
	};
}
