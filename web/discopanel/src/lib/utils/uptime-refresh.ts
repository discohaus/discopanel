// GetServerActions returns up to maxServerActions rows in ascending id order.
const PAGE_SIZE = 2000;

export function createUptimeRefresh<T extends { id: bigint }>(
	fetchPage: (afterId: bigint) => Promise<T[]>,
	publish: (actions: T[]) => void,
	advance: (now: number) => void
) {
	let afterId = 0n;
	let disposed = false;
	let busy = false;
	let pending = false;

	async function refresh() {
		if (disposed) return;
		advance(Date.now());
		if (busy) {
			pending = true;
			return;
		}

		busy = true;
		try {
			do {
				pending = false;
				const page = await fetchPage(afterId);
				if (disposed) return;
				const last = page.at(-1);
				if (last && last.id > afterId) {
					publish(page);
					afterId = last.id;
					if (page.length === PAGE_SIZE) pending = true;
				}
			} while (pending);
		} catch {
			// Keep the last successful cursor and retry on the next tick.
		} finally {
			busy = false;
		}
	}

	const timer = setInterval(refresh, 30_000);
	return {
		refresh,
		dispose() {
			disposed = true;
			clearInterval(timer);
		}
	};
}
