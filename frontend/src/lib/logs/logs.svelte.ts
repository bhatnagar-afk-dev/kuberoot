// Reactive state for log streams. Lines and status come from LogService as
// events; the lines themselves stay in Go's line store, and the UI holds a
// window of them (see window.ts).
import { Events } from '@wailsio/runtime';
import { LogService } from '../../../bindings/kuberoot.in/kuberoot/app';
import { SourcePhase, StreamPhase, View } from '../../../bindings/kuberoot.in/kuberoot/internal/logs';
import type { Batch, Containers, SourceStatus, Status } from '../../../bindings/kuberoot.in/kuberoot/internal/logs';
import type { Logs as LogSettings } from '../../../bindings/kuberoot.in/kuberoot/internal/settings';
import type { LogLine, LogViewHandle } from '../editor/types';
import type { ObjectRef } from '../resources/resources.svelte';
import { LogWindow, type StoredLine, type StoredMarker, type WindowState } from './window';

export type { Containers, LogSettings, SourceStatus, Status };
export { SourcePhase, StreamPhase };

/** Container choices beside the names: the default one, or all of them. */
export const DEFAULT_CONTAINER = '';
export const ALL_CONTAINERS = '*';

/** What a stream reads; changing any of it starts a new stream. */
export interface StreamOptions {
  container: string;
  pods: string[]; // workloads and Services: chosen pods; empty = all
  follow: boolean;
  previous: boolean;
  tailLines: number; // 0 = all
  sinceSeconds: number; // 0 = no limit
}

/** How lines are shown; changing it never restarts the stream. */
export interface Display {
  timestamps: boolean;
  wrap: boolean;
}

const streams = new Map<string, LogStream>();
let listening = false;
let seq = 0;
// Stream IDs must be unique per app session, which outlives a page load.
const idPrefix = Math.random().toString(36).slice(2, 10);

function listen() {
  if (listening) return;
  listening = true;
  // Events for stopped streams (in flight when Stop ran) are dropped.
  Events.On('logs:lines', (ev) => streams.get(ev.data.streamId)?.onLines(ev.data));
  Events.On('logs:status', (ev) => streams.get(ev.data.streamId)?.onStatus(ev.data));
  // A reload would leave the streams running in the backend, which outlives
  // the page, sending lines nobody reads.
  window.addEventListener('pagehide', () => {
    for (const s of [...streams.values()]) s.stop();
  });
}

const emptyWindow: WindowState = { top: -1, start: 0, first: 0, total: 0, following: true, live: true, atFirst: true };

/**
 * One stream of a Logs tab. attach() starts it once the log view exists;
 * stop() ends it and deletes its lines.
 */
export class LogStream {
  status: Status = $state.raw({ streamId: '', phase: StreamPhase.StreamStarting, sources: [] });
  win: WindowState = $state.raw(emptyWindow);

  private id = '';
  private view: LogViewHandle | undefined;
  private window: LogWindow | undefined;
  private display: Display;
  private sources: SourceStatus[] = [];
  private colors = new Map<string, number>();
  private lineNumberFrom = -1;

  constructor(
    private ref: ObjectRef,
    readonly options: StreamOptions,
    display: Display,
  ) {
    this.display = display;
  }

  /** Whether lines carry their pod (workloads, Services) or container (all containers). */
  private get multiSource(): boolean {
    return !isPod(this.ref) || this.options.container === ALL_CONTAINERS;
  }

  /** Starts the stream into view. */
  attach(view: LogViewHandle) {
    this.view = view;
    this.window = new LogWindow(
      view,
      (from, count) => LogService.Lines(this.id, View.ViewAll, from, count).then((p) => p),
      (l, notes) => this.render(l, notes),
      (m) => this.markerText(m),
      (s) => this.onWindow(s),
    );
    view.onViewport((v) => this.window?.onViewport(v));
    view.onScrollUp(() => this.window?.onScrollUp());
    this.applyDisplay();
    void this.start();
  }

  private async start() {
    listen();
    this.id = `logs-${idPrefix}-${++seq}`;
    streams.set(this.id, this);
    this.status = { streamId: this.id, phase: StreamPhase.StreamStarting, sources: [] };
    await this.call(false);
  }

  /** Continues a stale stream after the cluster reconnected. */
  async resume() {
    if (!this.id || this.status.phase !== StreamPhase.StreamStale) return;
    await this.call(true);
  }

  private async call(resume: boolean) {
    const id = this.id;
    const o = this.options;
    try {
      await LogService.Start({
        streamId: id,
        target: this.ref,
        container: o.container,
        pods: o.pods,
        follow: o.follow,
        previous: o.previous,
        tailLines: o.tailLines,
        sinceSeconds: o.sinceSeconds,
        resume,
      });
    } catch (e) {
      if (this.id === id) {
        this.status = { streamId: id, phase: StreamPhase.StreamError, sources: this.status.sources, message: errorMessage(e) };
      }
    }
  }

  stop() {
    if (!this.id) return;
    streams.delete(this.id);
    void LogService.Stop(this.id);
    this.id = '';
  }

  onLines(b: Batch) {
    this.window?.onBatch(b);
  }

  onStatus(s: Status) {
    this.sources = s.sources ?? [];
    this.status = s;
  }

  jumpToLatest() {
    void this.window?.jumpToLatest();
  }

  jumpToFirst() {
    void this.window?.jumpToFirst();
  }

  setDisplay(d: Display) {
    this.display = d;
    this.applyDisplay();
  }

  private applyDisplay() {
    this.view?.setOptions({
      wrap: this.display.wrap,
      timestamps: this.display.timestamps,
      prefixes: this.multiSource,
      firstLineNumber: Math.max(1, this.win.start + 1),
    });
  }

  private onWindow(s: WindowState) {
    this.win = s;
    if (s.start !== this.lineNumberFrom) {
      this.lineNumberFrom = s.start;
      this.applyDisplay();
    }
  }

  private render(l: StoredLine, notes: string[]): LogLine {
    const line: LogLine = { text: l.x, time: formatTime(l.t) };
    if (notes.length > 0) line.notes = notes;
    if (this.multiSource) {
      const src = this.sources[l.s];
      if (src) {
        line.prefix = this.prefixOf(src);
        line.prefixColor = this.colorOf(isPod(this.ref) ? src.container : src.pod);
      }
    }
    return line;
  }

  private prefixOf(src: SourceStatus): string {
    if (isPod(this.ref)) return src.container;
    return this.options.container === ALL_CONTAINERS ? `${src.pod} ${src.container}` : src.pod;
  }

  private colorOf(key: string): number {
    let c = this.colors.get(key);
    if (c === undefined) {
      c = this.colors.size;
      this.colors.set(key, c);
    }
    return c;
  }

  private markerText(m: StoredMarker): string {
    const src = this.sources[m.s];
    const what = m.k === 'restarted' ? 'restarted' : 'disconnected, resumed';
    if (!src) return what;
    const name = isPod(this.ref) ? src.container : `${src.pod}/${src.container}`;
    return `${name} ${what}`;
  }
}

export function isPod(ref: ObjectRef): boolean {
  return ref.type.group === '' && ref.type.resource === 'pods';
}

/** RFC 3339 with milliseconds, in UTC like `kubectl logs --timestamps`. */
export function formatTime(t: string): string | undefined {
  if (!t || t.startsWith('0001-')) return undefined;
  const d = new Date(t);
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString();
}

/** Problems worth showing above the lines: sources that are not streaming normally. */
export function sourceProblems(sources: SourceStatus[]): SourceStatus[] {
  return sources.filter(
    (s) =>
      s.phase === SourcePhase.SourceForbidden ||
      s.phase === SourcePhase.SourceError ||
      // Connecting is momentary, and a lost connection is the stream's message.
      (s.phase === SourcePhase.SourceWaiting && s.message !== 'connecting' && s.message !== 'disconnected'),
  );
}

export async function loadContainers(ref: ObjectRef): Promise<Containers> {
  return LogService.Containers(ref);
}

export async function loadSettings(): Promise<LogSettings> {
  return LogService.Settings();
}

export async function saveSettings(s: LogSettings): Promise<void> {
  return LogService.SaveSettings(s);
}

export function errorMessage(e: unknown): string {
  const s = e instanceof Error ? e.message : String(e);
  return s.charAt(0).toUpperCase() + s.slice(1);
}
