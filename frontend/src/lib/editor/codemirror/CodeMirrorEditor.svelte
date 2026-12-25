<script lang="ts">
  import { onMount, untrack } from 'svelte';
  import type { CodeEditorProps } from '../types';
  import type { Editor } from './setup';

  let { value, language, readOnly, onChange, onLogView }: CodeEditorProps = $props();

  let host: HTMLDivElement;
  let editor: Editor | undefined = $state();

  onMount(() => {
    let destroyed = false;
    let destroy: (() => void) | undefined;
    // Loaded on first use, so CodeMirror isn't in the startup bundle. A log
    // view is driven through its handle; its language never changes.
    if (untrack(() => language) === 'log') {
      void import('./logview').then(({ createLogView }) => {
        if (destroyed) return;
        const view = createLogView(host);
        destroy = () => view.destroy();
        onLogView?.(view);
      });
    } else {
      void import('./setup').then(({ createEditor }) => {
        if (destroyed) return;
        editor = createEditor(host, { value, language, readOnly, onChange: (v) => onChange?.(v) });
        destroy = () => editor?.destroy();
      });
    }
    return () => {
      destroyed = true;
      destroy?.();
    };
  });

  $effect(() => editor?.setValue(value));
  $effect(() => editor?.setLanguage(language));
  $effect(() => editor?.setReadOnly(readOnly));
</script>

<div class="editor" bind:this={host}></div>

<style>
  .editor {
    height: 100%;
    min-height: 0;
    overflow: hidden;
  }
</style>
