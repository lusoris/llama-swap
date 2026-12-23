// @vitest-environment vitest-env-svelte-client
import type {
  ColumnDef,
  ColumnOrderState,
  ColumnVisibilityState,
  SortingState,
} from "@tanstack/table-core";
import { afterEach, describe, expect, it } from "vitest";

import { activityTableFeatures } from "../../../../components/activity-table/tableFeatures";
import { createSvelteTable } from "./data-table.svelte";

interface Item {
  name: string;
  count: number;
}

const columns: ColumnDef<typeof activityTableFeatures, Item>[] = [
  { id: "name", accessorKey: "name" },
  { id: "count", accessorKey: "count" },
];

let cleanup: (() => void) | undefined;

// Effects run in a microtask. Waiting for the next macrotask avoids flushSync,
// which is a no-op if "svelte" resolves to its server build under Node.
const flush = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

afterEach(() => cleanup?.());

// Renders the visible cell values into `seen` from an effect, as markup would:
// it only changes again if the reads inside it are tracked.
async function mount(manualSorting = false) {
  let data = $state.raw<Item[]>([
    { name: "a", count: 1 },
    { name: "b", count: 2 },
  ]);
  let sorting = $state<SortingState>([]);
  let columnVisibility = $state<ColumnVisibilityState>({});
  let columnOrder = $state<ColumnOrderState>(["name", "count"]);
  let seen: unknown[][] = [];

  const table = createSvelteTable({
    features: activityTableFeatures,
    columns,
    get data() {
      return data;
    },
    state: {
      get sorting() {
        return sorting;
      },
      get columnVisibility() {
        return columnVisibility;
      },
      get columnOrder() {
        return columnOrder;
      },
    },
    manualSorting,
    onSortingChange: (updater) => {
      sorting = typeof updater === "function" ? updater(sorting) : updater;
    },
    onColumnVisibilityChange: (updater) => {
      columnVisibility = typeof updater === "function" ? updater(columnVisibility) : updater;
    },
  });

  cleanup = $effect.root(() => {
    $effect(() => {
      seen = table.getRowModel().rows.map((row) => row.getVisibleCells().map((cell) => cell.getValue()));
    });
  });
  await flush();

  return {
    table,
    seen: () => seen,
    sorting: () => sorting,
    columnVisibility: () => columnVisibility,
    setData: (next: Item[]) => (data = next),
    setColumnOrder: (next: ColumnOrderState) => (columnOrder = next),
  };
}

describe("createSvelteTable", () => {
  it("reorders rows when a sort is toggled", async () => {
    const view = await mount();

    view.table.getColumn("count")?.toggleSorting(true);
    await flush();

    expect(view.sorting()).toEqual([{ id: "count", desc: true }]);
    expect(view.seen()).toEqual([
      ["b", 2],
      ["a", 1],
    ]);
  });

  it("keeps the given row order under manual sorting", async () => {
    const view = await mount(true);

    view.table.getColumn("count")?.toggleSorting(true);
    await flush();

    expect(view.sorting()).toEqual([{ id: "count", desc: true }]);
    expect(view.seen()).toEqual([
      ["a", 1],
      ["b", 2],
    ]);
  });

  it("removes the cells of a hidden column", async () => {
    const view = await mount();

    view.table.getColumn("name")?.toggleVisibility(false);
    await flush();

    expect(view.columnVisibility()).toEqual({ name: false });
    expect(view.seen()).toEqual([[1], [2]]);
  });

  it("reorders cells when the column order changes", async () => {
    const view = await mount();

    view.setColumnOrder(["count", "name"]);
    await flush();

    expect(view.seen()).toEqual([
      [1, "a"],
      [2, "b"],
    ]);
  });

  it("tracks sorting that the table holds itself", async () => {
    let seen: unknown[] = [];
    const table = createSvelteTable({
      features: activityTableFeatures,
      columns,
      data: [
        { name: "a", count: 1 },
        { name: "b", count: 2 },
      ],
    });
    cleanup = $effect.root(() => {
      $effect(() => {
        seen = table.getRowModel().rows.map((row) => row.original.name);
      });
    });
    await flush();
    expect(seen).toEqual(["a", "b"]);

    table.getColumn("count")?.toggleSorting(true);
    await flush();
    expect(seen).toEqual(["b", "a"]);
  });

  it("shows replaced data after a flush", async () => {
    const view = await mount();

    view.setData([{ name: "c", count: 3 }]);
    await flush();
    expect(view.seen()).toEqual([["c", 3]]);

    view.setData([]);
    await flush();
    expect(view.seen()).toEqual([]);
  });
});
