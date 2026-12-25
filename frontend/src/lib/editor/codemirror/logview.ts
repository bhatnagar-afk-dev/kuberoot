// The log view: a read-only CodeMirror document of a window of log lines,
// with prefixes, timestamps and notes drawn as decorations so toggling them
// never rebuilds the text. Lines come and go at both ends through
// LogViewHandle; CodeMirror only renders what is on screen.
import { defaultKeymap } from '@codemirror/commands';
import { Compartment, EditorState, RangeSetBuilder, StateEffect, StateField, type ChangeSpec } from '@codemirror/state';
import {
  Decoration,
  EditorView,
  ViewPlugin,
  WidgetType,
  drawSelection,
  keymap,
  lineNumbers,
  type DecorationSet,
  type ViewUpdate,
} from '@codemirror/view';
import type { LogLine, LogViewHandle, LogViewOptions, LogViewport } from '../types';
import { theme } from './theme';

type Meta = Omit<LogLine, 'text'>;

/** Tells the decorations that the lines' metadata or the options changed. */
const refresh = StateEffect.define<null>();

class PrefixWidget extends WidgetType {
  constructor(
    readonly time: string | undefined,
    readonly prefix: string | undefined,
    readonly color: number,
  ) {
    super();
  }
  eq(o: PrefixWidget) {
    return o.time === this.time && o.prefix === this.prefix && o.color === this.color;
  }
  toDOM() {
    const span = document.createElement('span');
    span.className = 'cm-log-meta';
    if (this.time) {
      const t = document.createElement('span');
      t.className = 'cm-log-time';
      t.textContent = this.time;
      span.append(t);
    }
    if (this.prefix) {
      const p = document.createElement('span');
      p.className = `cm-log-prefix cm-log-c${this.color % 8}`;
      p.textContent = this.prefix;
      span.append(p);
    }
    return span;
  }
  ignoreEvent() {
    return false;
  }
}

class NoteWidget extends WidgetType {
  constructor(readonly notes: string[]) {
    super();
  }
  eq(o: NoteWidget) {
    return o.notes.join('\n') === this.notes.join('\n');
  }
  toDOM() {
    const div = document.createElement('div');
    div.className = 'cm-log-notes';
    for (const n of this.notes) {
      const row = document.createElement('div');
      row.className = 'cm-log-note';
      row.textContent = `── ${n} ──`;
      div.append(row);
    }
    return div;
  }
}

const logTheme = EditorView.theme({
  '.cm-log-meta': { userSelect: 'none' },
  '.cm-log-time': { color: 'var(--muted)', marginRight: '1ch' },
  '.cm-log-prefix': { marginRight: '1ch', fontWeight: '600' },
  '.cm-log-c0': { color: 'var(--log-c0, #326ce5)' },
  '.cm-log-c1': { color: 'var(--log-c1, #1f9d55)' },
  '.cm-log-c2': { color: 'var(--log-c2, #a64d00)' },
  '.cm-log-c3': { color: 'var(--log-c3, #8a3ab9)' },
  '.cm-log-c4': { color: 'var(--log-c4, #0f7f8c)' },
  '.cm-log-c5': { color: 'var(--log-c5, #b5306e)' },
  '.cm-log-c6': { color: 'var(--log-c6, #6b6f00)' },
  '.cm-log-c7': { color: 'var(--log-c7, #5f6877)' },
  '.cm-log-notes': { color: 'var(--muted)', fontStyle: 'italic', padding: '2px 0' },
});

/** Creates a log view in parent. */
export function createLogView(parent: HTMLElement): LogViewHandle & { destroy(): void } {
  let meta: Meta[] = [];
  let opts: LogViewOptions = { wrap: true, timestamps: false, prefixes: true, firstLineNumber: 0 };
  let viewportCb: ((v: LogViewport) => void) | undefined;
  let scrollUpCb: (() => void) | undefined;
  const wrap = new Compartment();
  const gutter = new Compartment();

  function gutterExt() {
    if (opts.firstLineNumber <= 0) return [];
    const first = opts.firstLineNumber;
    return lineNumbers({ formatNumber: (n) => (meta.length === 0 ? '' : String(n - 1 + first)) });
  }

  // Notes are block widgets, which must come from a state field.
  const notes = StateField.define<DecorationSet>({
    create: () => Decoration.none,
    update(deco, tr) {
      if (!tr.docChanged && !tr.effects.some((e) => e.is(refresh))) return deco;
      const b = new RangeSetBuilder<Decoration>();
      const doc = tr.state.doc;
      for (let i = 0; i < meta.length && i < doc.lines; i++) {
        const n = meta[i].notes;
        if (n && n.length > 0) {
          b.add(doc.line(i + 1).from, doc.line(i + 1).from, Decoration.widget({ widget: new NoteWidget(n), block: true, side: -1 }));
        }
      }
      return b.finish();
    },
    provide: (f) => EditorView.decorations.from(f),
  });

  // Prefixes and timestamps, for the visible lines only.
  const prefixes = ViewPlugin.fromClass(
    class {
      decorations: DecorationSet;
      constructor(v: EditorView) {
        this.decorations = this.build(v);
      }
      update(u: ViewUpdate) {
        if (u.docChanged || u.viewportChanged || u.transactions.some((t) => t.effects.some((e) => e.is(refresh)))) {
          this.decorations = this.build(u.view);
        }
      }
      build(v: EditorView): DecorationSet {
        const b = new RangeSetBuilder<Decoration>();
        if (!opts.timestamps && !opts.prefixes) return b.finish();
        const doc = v.state.doc;
        for (const r of v.visibleRanges) {
          for (let ln = doc.lineAt(r.from).number; ln <= doc.lineAt(r.to).number; ln++) {
            const m = meta[ln - 1];
            if (!m) continue;
            const time = opts.timestamps ? m.time : undefined;
            const prefix = opts.prefixes ? m.prefix : undefined;
            if (!time && !prefix) continue;
            const from = doc.line(ln).from;
            b.add(from, from, Decoration.widget({ widget: new PrefixWidget(time, prefix, m.prefixColor ?? 0), side: -1 }));
          }
        }
        return b.finish();
      }
    },
    { decorations: (p) => p.decorations },
  );

  const view = new EditorView({
    parent,
    state: EditorState.create({
      doc: '',
      extensions: [
        gutter.of(gutterExt()),
        drawSelection(),
        keymap.of(defaultKeymap),
        EditorState.readOnly.of(true),
        EditorView.editable.of(false),
        EditorView.contentAttributes.of({ tabindex: '0', 'aria-label': 'Log' }),
        wrap.of(EditorView.lineWrapping),
        notes,
        prefixes,
        theme,
        logTheme,
        EditorView.updateListener.of((u) => {
          if (u.docChanged || u.viewportChanged || u.geometryChanged) report();
        }),
      ],
    }),
  });
  // Scrolling by hand, as opposed to lines arriving or a jump.
  let dragging = false;
  let lastScrollTop = 0;
  const onScroll = () => {
    const top = view.scrollDOM.scrollTop;
    if (dragging && top < lastScrollTop) scrollUpCb?.();
    lastScrollTop = top;
    report();
  };
  const onWheel = (e: WheelEvent) => {
    if (e.deltaY < 0) scrollUpCb?.();
  };
  const onKey = (e: KeyboardEvent) => {
    if (e.key === 'PageUp' || e.key === 'ArrowUp' || (e.key === 'Home' && (e.ctrlKey || e.metaKey))) scrollUpCb?.();
  };
  const onDown = () => (dragging = true);
  const onUp = () => (dragging = false);
  const dom = view.scrollDOM;
  dom.addEventListener('scroll', onScroll, { passive: true });
  dom.addEventListener('wheel', onWheel, { passive: true });
  dom.addEventListener('keydown', onKey);
  dom.addEventListener('pointerdown', onDown);
  window.addEventListener('pointerup', onUp);

  let reportQueued = false;
  function report() {
    if (!viewportCb || reportQueued) return;
    reportQueued = true;
    view.requestMeasure({
      read(v): LogViewport {
        reportQueued = false;
        const s = v.scrollDOM;
        const atEnd = s.scrollTop + s.clientHeight >= s.scrollHeight - 4;
        if (meta.length === 0) return { first: 0, last: 0, count: 0, atEnd: true };
        const pad = v.documentPadding.top;
        const top = v.lineBlockAtHeight(Math.max(0, s.scrollTop - pad));
        const bottom = v.lineBlockAtHeight(Math.max(0, s.scrollTop + s.clientHeight - pad - 1));
        const first = v.state.doc.lineAt(top.from).number - 1;
        const last = v.state.doc.lineAt(bottom.from).number - 1;
        return { first: Math.min(first, meta.length - 1), last: Math.min(last, meta.length - 1), count: meta.length, atEnd };
      },
      write(vp) {
        // Outside the update: the callback may change the document.
        queueMicrotask(() => viewportCb?.(vp));
      },
    });
  }

  const join = (lines: LogLine[]) => lines.map((l) => l.text).join('\n');
  const metaOf = (lines: LogLine[]): Meta[] =>
    lines.map((l) => ({ prefix: l.prefix, prefixColor: l.prefixColor, time: l.time, notes: l.notes }));

  /** Applies changes, keeping the reader on the same line. */
  function change(spec: ChangeSpec, keepScroll: boolean) {
    const changes = view.state.changes(spec);
    const effects: StateEffect<unknown>[] = [refresh.of(null)];
    const snapshot = keepScroll ? view.scrollSnapshot().map(changes) : undefined;
    if (snapshot) effects.push(snapshot);
    view.dispatch({ changes, effects });
  }

  return {
    append(lines) {
      if (lines.length === 0) return;
      if (meta.length === 0) {
        meta = metaOf(lines);
        change({ from: 0, to: view.state.doc.length, insert: join(lines) }, false);
        return;
      }
      meta.push(...metaOf(lines));
      change({ from: view.state.doc.length, insert: '\n' + join(lines) }, true);
    },
    prepend(lines) {
      if (lines.length === 0) return;
      if (meta.length === 0) {
        this.append(lines);
        return;
      }
      meta = [...metaOf(lines), ...meta];
      change({ from: 0, insert: join(lines) + '\n' }, true);
    },
    trim(from, n) {
      n = Math.min(n, meta.length);
      if (n <= 0) return;
      if (n === meta.length) {
        meta = [];
        change({ from: 0, to: view.state.doc.length }, false);
        return;
      }
      const doc = view.state.doc;
      if (from === 'top') {
        meta = meta.slice(n);
        change({ from: 0, to: doc.line(n + 1).from }, true);
      } else {
        meta = meta.slice(0, meta.length - n);
        change({ from: doc.line(meta.length).to, to: doc.length }, true);
      }
    },
    replace(lines, anchor) {
      meta = metaOf(lines);
      view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: join(lines) }, effects: refresh.of(null) });
      const doc = view.state.doc;
      const pos = anchor === 'end' || lines.length === 0 ? doc.length : doc.line(Math.min(anchor, doc.lines - 1) + 1).from;
      view.dispatch({ effects: EditorView.scrollIntoView(pos, { y: anchor === 'end' ? 'end' : 'start' }) });
    },
    addNotes(index, extra) {
      const m = meta[index];
      if (!m || extra.length === 0) return;
      m.notes = [...(m.notes ?? []), ...extra];
      view.dispatch({ effects: [refresh.of(null), view.scrollSnapshot()] });
    },
    setOptions(o) {
      const wrapChanged = o.wrap !== opts.wrap;
      const gutterChanged = o.firstLineNumber !== opts.firstLineNumber;
      opts = { ...o };
      const effects: StateEffect<unknown>[] = [refresh.of(null)];
      // Only a change of wrapping moves lines; a snapshot otherwise would
      // undo a scroll to the end that is not drawn yet.
      if (wrapChanged) effects.push(view.scrollSnapshot(), wrap.reconfigure(o.wrap ? EditorView.lineWrapping : []));
      if (gutterChanged) effects.push(gutter.reconfigure(gutterExt()));
      view.dispatch({ effects });
    },
    scrollToEnd() {
      view.dispatch({ effects: EditorView.scrollIntoView(view.state.doc.length, { y: 'end' }) });
    },
    onViewport(cb) {
      viewportCb = cb;
      report();
    },
    onScrollUp(cb) {
      scrollUpCb = cb;
    },
    destroy() {
      dom.removeEventListener('scroll', onScroll);
      dom.removeEventListener('wheel', onWheel);
      dom.removeEventListener('keydown', onKey);
      dom.removeEventListener('pointerdown', onDown);
      window.removeEventListener('pointerup', onUp);
      view.destroy();
    },
  };
}
