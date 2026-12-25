<script lang="ts">
  let {
    pods,
    selected,
    onchange,
  }: {
    /** The workload's pods when the tab opened. */
    pods: string[];
    /** Chosen pods; empty means all, including pods created later. */
    selected: string[];
    onchange: (pods: string[]) => void;
  } = $props();

  let open = $state(false);
  let picked: string[] = $state([]);
  let root: HTMLElement | undefined = $state();

  const label = $derived(
    selected.length === 0 ? 'All pods' : selected.length === 1 ? selected[0] : `${selected.length} pods`,
  );

  function toggleOpen() {
    open = !open;
    if (open) picked = [...selected];
  }

  function toggle(name: string) {
    picked = picked.includes(name) ? picked.filter((p) => p !== name) : [...picked, name];
  }

  function apply(list: string[]) {
    open = false;
    // Every pod picked is the same as all of them, except for pods created later.
    onchange(list.length === pods.length && pods.length > 0 ? [] : list);
  }

  function onwindowclick(e: MouseEvent) {
    if (open && root && !root.contains(e.target as Node)) open = false;
  }

  function onkeydown(e: KeyboardEvent) {
    if (e.key === 'Escape' && open) {
      e.preventDefault();
      open = false;
    }
  }
</script>

<svelte:window onclick={onwindowclick} />

<div class="picker" bind:this={root}>
  <button class="trigger" aria-haspopup="listbox" aria-expanded={open} onclick={toggleOpen} title="Pods to read logs from">
    {label} ▾
  </button>
  {#if open}
    <!-- svelte-ignore a11y_no_static_element_interactions -->
    <div class="pop" {onkeydown}>
      <div class="list" role="listbox" aria-multiselectable="true" aria-label="Pods">
        {#each pods as p (p)}
          <label>
            <input type="checkbox" checked={picked.includes(p)} onchange={() => toggle(p)} />
            <span title={p}>{p}</span>
          </label>
        {:else}
          <div class="none">No pods</div>
        {/each}
      </div>
      <div class="actions">
        <button onclick={() => apply([])}>All pods</button>
        <button class="primary" disabled={picked.length === 0} onclick={() => apply(picked)}>Show selected</button>
      </div>
    </div>
  {/if}
</div>

<style>
  .picker { position: relative; }
  button {
    border: 0;
    background: none;
    color: var(--muted);
    font: inherit;
    cursor: pointer;
  }
  .trigger {
    max-width: 200px;
    padding: 3px 8px;
    border: 1px solid var(--border);
    border-radius: 6px;
    background: var(--surface);
    color: var(--text);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .pop {
    position: absolute;
    left: 0;
    top: 26px;
    z-index: 5;
    width: 280px;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--surface);
    box-shadow: 0 6px 20px rgb(0 0 0 / 0.15);
  }
  .list {
    max-height: 260px;
    overflow: auto;
    padding: 6px 0;
  }
  label {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 3px 10px;
  }
  label:hover { background: var(--hover); }
  label span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .none {
    padding: 6px 10px;
    color: var(--muted);
  }
  .actions {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
    padding: 6px 10px;
    border-top: 1px solid var(--border);
  }
  .actions button {
    padding: 3px 8px;
    border-radius: 4px;
  }
  .actions button:hover { background: var(--hover); color: var(--text); }
  .primary { color: var(--accent); }
  .primary:disabled { opacity: 0.5; cursor: default; }
</style>
