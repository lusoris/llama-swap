// Vitest environment for runes tests, picked by name with
// "@vitest-environment vitest-env-svelte-client": Node globals, but Svelte modules compiled
// for the client. The default "node" environment compiles them for the server,
// where state is not tracked and effects never run.
export default {
  name: "svelte-client",
  viteEnvironment: "client",
  setup() {
    return { teardown: () => undefined };
  },
};
