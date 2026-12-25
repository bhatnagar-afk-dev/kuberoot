<script lang="ts">
  import { onDestroy, onMount, untrack } from 'svelte';
  import CodeEditor from '../editor/CodeEditor.svelte';
  import type { LogViewHandle } from '../editor/types';
  import type { DetailTabProps } from '../resources/detail/types';
  import PodPicker from './PodPicker.svelte';
  import {
    ALL_CONTAINERS,
    DEFAULT_CONTAINER,
    LogStream,
    StreamPhase,
    SourcePhase,
    errorMessage,
    isPod,
    loadContainers,
    loadSettings,
    saveSettings,
    sourceProblems,
    type Containers,
    type LogSettings,
    type StreamOptions,
  } from './logs.svelte';

  let { ref, live }: DetailTabProps = $props();

  const tailChoices = [100, 1000, 10000, 0];
  const sinceChoices: { label: string; seconds: number }[] = [
    { label: 'Any time', seconds: 0 },
    { label: 'Last 5 min', seconds: 300 },
    { label: 'Last 15 min', seconds: 900 },
    { label: 'Last hour', seconds: 3600 },
    { label: 'Last 6 hours', seconds: 21600 },
    { label: 'Last 24 hours', seconds: 86400 },
  ];
  const storeChoices = [25, 50, 100, 250];

  let containers: Containers | undefined = $state.raw();
  let settings: LogSettings | undefined = $state.raw();
  let loadError = $state('');
  let options: StreamOptions | undefined = $state.raw();
  let stream: LogStream | undefined = $state.raw();
  let showAllProblems = $state(false);
  let menuOpen = $state(false);

  const workload = $derived(!isPod(ref));

  onMount(() => {
    // The tab is re-created for each object, so ref never changes here.
    const target = untrack(() => ref);
    Promise.all([loadSettings(), loadContainers(target)])
      .then(([s, c]) => {
        settings = s;
        containers = c;
        options = {
          container: DEFAULT_CONTAINER,
          pods: [],
          follow: true,
          previous: false,
          tailLines: s.tailLines,
          sinceSeconds: 0,
        };
      })
      .catch((e) => (loadError = errorMessage(e)));
  });

  // One stream per set of options; the log view is re-created with it (see
  // the #key below), so old lines never mix with new ones.
  $effect(() => {
    const o = options;
    const s = settings;
    if (!o || !s) return;
    untrack(() => {
      stream?.stop();
      stream = new LogStream(ref, o, { timestamps: s.timestamps, wrap: s.wrap });
    });
  });
  onDestroy(() => stream?.stop());

  function attach(h: LogViewHandle) {
    stream?.attach(h);
  }

  // Display toggles apply at once, without restarting.
  $effect(() => {
    const s = settings;
    if (s) untrack(() => stream?.setDisplay({ timestamps: s.timestamps, wrap: s.wrap }));
  });

  // The stream goes stale with the connection; continue it on reconnect.
  let wasLive = untrack(() => live);
  $effect(() => {
    const now = live;
    untrack(() => {
      if (now && !wasLive) void stream?.resume();
      wasLive = now;
    });
  });

  function setOption<K extends keyof StreamOptions>(k: K, v: StreamOptions[K]) {
    if (!options || options[k] === v) return;
    options = { ...options, [k]: v };
  }

  function updateSettings(patch: Partial<LogSettings>) {
    if (!settings) return;
    settings = { ...settings, ...patch };
    void saveSettings(settings).catch(() => {
      // Not remembered; the change still applies to this tab.
    });
  }

  function setTail(n: number) {
    updateSettings({ tailLines: n });
    setOption('tailLines', n);
  }

  function containerLabel(name: string, kind: string): string {
    const k = kind === 'init' ? ' (init)' : kind === 'ephemeral' ? ' (ephemeral)' : '';
    return name + k;
  }

  const status = $derived(stream?.status);
  const sources = $derived(status?.sources ?? []);
  const problems = $derived(sourceProblems(sources));
  const shownProblems = $derived(showAllProblems ? problems : problems.slice(0, 3));
  const win = $derived(stream?.win);

  const message = $derived.by(() => {
    if (!status) return '';
    switch (status.phase) {
      case StreamPhase.StreamError:
        return status.message ?? 'The logs could not be read.';
      case StreamPhase.StreamStale:
        return 'Disconnected. The lines so far are kept; the stream continues when the cluster reconnects.';
      case StreamPhase.StreamEnded:
        return status.message ? `The log ended: ${status.message}` : 'The log ended.';
      case StreamPhase.StreamStarting:
        return sources.length === 0 ? (workload ? 'Finding pods…' : 'Starting…') : '';
      default:
        if (sources.length === 0) return workload ? 'No pods to read logs from.' : '';
        return status.message ?? '';
    }
  });
  const bad = $derived(status?.phase === StreamPhase.StreamError);
  const empty = $derived(!!win && win.total === 0);

  function problemText(p: { pod: string; container: string; phase: SourcePhase; message?: string }): string {
    const name = workload ? `${p.pod}/${p.container}` : p.container;
    const what =
      p.phase === SourcePhase.SourceForbidden
        ? 'no permission to read logs'
        : p.phase === SourcePhase.SourceWaiting
          ? `waiting${p.message ? `: ${p.message}` : ''}`
          : (p.message ?? 'error');
    return `${name}: ${what}`;
  }

  function onwindowclick(e: MouseEvent) {
    if (menuOpen && !(e.target as HTMLElement).closest('.menu-wrap')) menuOpen = false;
  }
</script>

<svelte:window onclick={onwindowclick} />

{#if loadError}
  <div class="state error" role="alert">{loadError}</div>
{:else if !options || !containers || !settings}
  <div class="state">Loading…</div>
{:else}
  <div class="toolbar">
    <select
      aria-label="Container"
      value={options.container}
      onchange={(e) => setOption('container', e.currentTarget.value)}
    >
      <option value={DEFAULT_CONTAINER}>
        {containers.default ? `${containers.default} (default)` : 'Default container'}
      </option>
      {#each containers.containers ?? [] as c (c.name)}
        {#if c.name !== containers.default}
          <option value={c.name}>{containerLabel(c.name, c.kind)}</option>
        {/if}
      {/each}
      <option value={ALL_CONTAINERS}>All containers</option>
    </select>
    {#if workload}
      <PodPicker pods={containers.pods ?? []} selected={options.pods} onchange={(p) => setOption('pods', p)} />
    {/if}
    <select aria-label="Tail lines" value={options.tailLines} onchange={(e) => setTail(Number(e.currentTarget.value))}>
      {#each tailChoices as n (n)}
        <option value={n}>{n === 0 ? 'All lines' : `Last ${n.toLocaleString()}`}</option>
      {/each}
    </select>
    <select
      aria-label="Since"
      value={options.sinceSeconds}
      onchange={(e) => setOption('sinceSeconds', Number(e.currentTarget.value))}
    >
      {#each sinceChoices as c (c.seconds)}
        <option value={c.seconds}>{c.label}</option>
      {/each}
    </select>
    <label title="Stream new lines as they are written">
      <input type="checkbox" checked={options.follow} onchange={(e) => setOption('follow', e.currentTarget.checked)} />
      Follow
    </label>
    <label title="The previous (crashed) container's log">
      <input type="checkbox" checked={options.previous} onchange={(e) => setOption('previous', e.currentTarget.checked)} />
      Previous
    </label>
    <label>
      <input
        type="checkbox"
        checked={settings.timestamps}
        onchange={(e) => updateSettings({ timestamps: e.currentTarget.checked })}
      />
      Timestamps
    </label>
    <label>
      <input type="checkbox" checked={settings.wrap} onchange={(e) => updateSettings({ wrap: e.currentTarget.checked })} />
      Wrap
    </label>
    <div class="menu-wrap">
      <button class="icon" aria-label="Log options" aria-expanded={menuOpen} onclick={() => (menuOpen = !menuOpen)}>⋯</button>
      {#if menuOpen}
        <div class="menu" role="dialog" aria-label="Log options">
          <label>
            Keep received lines up to
            <select
              aria-label="Size limit"
              value={settings.storeMB}
              onchange={(e) => updateSettings({ storeMB: Number(e.currentTarget.value) })}
            >
              {#each storeChoices as mb (mb)}
                <option value={mb}>{mb} MB</option>
              {/each}
            </select>
          </label>
          <p class="hint">Applies to streams started after the change. Beyond it, the oldest lines are dropped.</p>
        </div>
      {/if}
    </div>
  </div>

  {#if message || problems.length > 0}
    <div class={["strip", { bad }]} role="status">
      {#if message}<div>{message}</div>{/if}
      {#each shownProblems as p (p.pod + '/' + p.container)}
        <div class={["problem", { forbidden: p.phase === SourcePhase.SourceForbidden }]}>{problemText(p)}</div>
      {/each}
      {#if problems.length > 3}
        <button class="link" onclick={() => (showAllProblems = !showAllProblems)}>
          {showAllProblems ? 'Show fewer' : `${problems.length - 3} more…`}
        </button>
      {/if}
    </div>
  {/if}

  {#if win && win.atFirst && win.first > 0}
    <div class="strip">Older lines were dropped ({settings.storeMB} MB limit).</div>
  {/if}

  <div class="log">
    {#key stream}
      <CodeEditor value="" language="log" readOnly={true} onLogView={attach} />
    {/key}
    {#if empty && status?.phase === StreamPhase.StreamStreaming && sources.length > 0}
      <div class="overlay">No lines yet.</div>
    {/if}
    {#if win && !win.following && win.total > 0}
      <button class="jump" onclick={() => stream?.jumpToLatest()}>↓ Jump to latest</button>
    {/if}
  </div>

  <div class="footer">
    {#if win && win.top >= 0}
      <span>Line {(win.top + 1).toLocaleString()} of {win.total.toLocaleString()}</span>
      {#if !win.atFirst}
        <button class="link" onclick={() => stream?.jumpToFirst()}>Jump to first</button>
      {/if}
    {:else if win && win.total > 0}
      <span>{win.total.toLocaleString()} lines</span>
    {/if}
  </div>
{/if}

<style>
  .state {
    padding: 16px;
    color: var(--muted);
  }
  .state.error { color: var(--text); }
  .toolbar {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 6px 10px;
    padding: 8px 12px;
    border-bottom: 1px solid var(--border);
    font-size: 12px;
  }
  select {
    max-width: 200px;
    padding: 3px 6px;
    border: 1px solid var(--border);
    border-radius: 6px;
    background: var(--surface);
    color: var(--text);
    font: inherit;
  }
  label {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    white-space: nowrap;
  }
  button {
    border: 0;
    background: none;
    color: var(--muted);
    font: inherit;
    cursor: pointer;
  }
  .icon {
    padding: 0 6px;
    border-radius: 4px;
    font-size: 14px;
  }
  .icon:hover { background: var(--hover); color: var(--text); }
  .menu-wrap {
    position: relative;
    margin-left: auto;
  }
  .menu {
    position: absolute;
    right: 0;
    top: 24px;
    z-index: 5;
    width: 260px;
    padding: 10px 12px;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--surface);
    box-shadow: 0 6px 20px rgb(0 0 0 / 0.15);
  }
  .menu label { white-space: normal; }
  .hint {
    margin: 8px 0 0;
    color: var(--muted);
  }
  .strip {
    padding: 6px 12px;
    border-bottom: 1px solid var(--border);
    background: var(--bg);
    font-size: 12px;
  }
  .strip.bad {
    border-color: var(--warn);
    background: var(--warn-bg);
  }
  .problem { color: var(--muted); }
  .problem.forbidden { color: var(--warn); }
  .link {
    padding: 0;
    color: var(--accent);
  }
  .log {
    position: relative;
    flex: 1;
    min-height: 0;
  }
  .overlay {
    position: absolute;
    inset: 40% 0 auto;
    text-align: center;
    color: var(--muted);
    pointer-events: none;
  }
  .jump {
    position: absolute;
    right: 16px;
    bottom: 12px;
    padding: 4px 10px;
    border: 1px solid var(--border);
    border-radius: 999px;
    background: var(--surface);
    color: var(--text);
    box-shadow: 0 2px 8px rgb(0 0 0 / 0.15);
  }
  .footer {
    display: flex;
    gap: 12px;
    min-height: 22px;
    align-items: center;
    padding: 2px 12px;
    border-top: 1px solid var(--border);
    color: var(--muted);
    font-size: 12px;
  }
</style>
