import {
	type RowData,
	type Table,
	type TableFeatures,
	type TableOptions,
	constructTable,
} from "@tanstack/table-core";
import type { TableReactivityBindings } from "@tanstack/table-core/reactivity";
import { untrack } from "svelte";

function unsupported(): never {
	throw new Error("createSvelteTable: atom subscriptions are not supported");
}

function isUpdater<T>(next: T | ((previous: T) => T)): next is (previous: T) => T {
	return typeof next === "function";
}

/**
 * table-core reactivity backed by runes. Values live in `$state.raw` and derived
 * atoms recompute on every read, so any table API read inside a template,
 * `$derived` or `$effect` depends on exactly the runes it touched.
 */
function runeReactivity(): TableReactivityBindings {
	return {
		createOptionsStore: true,
		wrapExternalAtoms: false,
		addSubscription: unsupported,
		createWritableAtom: <T>(initialValue: T) => {
			let value = $state.raw(initialValue);
			return {
				get: () => value,
				set: (next: T | ((previous: T) => T)) => {
					value = isUpdater(next) ? next(untrack(() => value)) : next;
				},
				subscribe: unsupported,
			};
		},
		createReadonlyAtom: <T>(fn: () => T) => ({ get: fn, subscribe: unsupported }),
		untrack,
		batch: (fn) => fn(),
		schedule: (fn) => queueMicrotask(fn),
	};
}

/**
 * Creates a reactive TanStack table object for Svelte.
 *
 * Getters on `options` (such as `data`, `columns` and the slices in `state`) are
 * kept as getters, so the table reads their current value on every access.
 *
 * @param options Table options, including the registered `features`.
 * @returns A table whose API reads are tracked by Svelte.
 * @example
 * ```svelte
 * <script>
 *   const table = createSvelteTable({ features, columns, get data() { return data } })
 * </script>
 *
 * <table>
 *   <thead>
 *     {#each table.getHeaderGroups() as headerGroup}
 *       <tr>
 *         {#each headerGroup.headers as header}
 *           <th colspan={header.colSpan}>
 *             <FlexRender content={header.column.columnDef.header} context={header.getContext()} />
 *           </th>
 *         {/each}
 *       </tr>
 *     {/each}
 *   </thead>
 *   <!-- ... -->
 * </table>
 * ```
 */
export function createSvelteTable<TFeatures extends TableFeatures, TData extends RowData>(
	options: TableOptions<TFeatures, TData>
): Table<TFeatures, TData> {
	const table = constructTable<TFeatures, TData>({
		...options,
		features: { ...options.features, coreReactivityFeature: runeReactivity() },
		// Copies property descriptors: the default merge spreads the options,
		// which would freeze every getter at its first value.
		mergeOptions: (current, next) =>
			Object.defineProperties({ ...current }, Object.getOwnPropertyDescriptors(next)),
	});

	// constructTable copies option values once; put the caller's getters back.
	table.setOptions(() => options);

	return table;
}
