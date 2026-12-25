// The window of a log stream that the UI holds: at most `max` lines, a
// contiguous run of seqs from the Go line store. Live batches append to it
// while it reaches the stream's end; scrolling near either edge loads the
// next page from the store and trims the far end. Nothing here knows about
// Svelte or CodeMirror, so it is tested with fakes.
import type { LogLine, LogViewHandle, LogViewport } from '../editor/types';

/** A stored line, as LogService sends it (short JSON keys). */
export interface StoredLine {
  n: number; // seq
  s: number; // source index
  t: string; // RFC 3339 time
  x: string; // text
}

export interface StoredMarker {
  n: number; // goes before the line with this seq
  s: number;
  k: string; // restarted | resumed
}

export interface LinePage {
  lines: StoredLine[] | null;
  markers?: StoredMarker[] | null;
  atStart: boolean;
  atEnd: boolean;
}

export interface LineBatch {
  lines: StoredLine[] | null;
  markers?: StoredMarker[] | null;
  skipped?: number;
  first: number;
  total: number;
}

/** Reads stored lines; see LogService.Lines. */
export type Pager = (fromSeq: number, count: number) => Promise<LinePage>;

/** Turns a stored line and the notes above it into what the view shows. */
export type Render = (line: StoredLine, notes: string[]) => LogLine;

/** The part of LogViewHandle the window drives. */
export type WindowView = Pick<LogViewHandle, 'append' | 'prepend' | 'trim' | 'replace' | 'addNotes' | 'scrollToEnd'>;

/** What the footer and buttons show. */
export interface WindowState {
  /** Seq of the first visible line, or -1 when nothing is shown. */
  top: number;
  /** Seq of the window's first line. */
  start: number;
  first: number; // oldest seq in the store
  total: number; // lines received
  following: boolean;
  live: boolean;
  /** The window starts at the store's first line and the reader is at its top. */
  atFirst: boolean;
}

export interface WindowOptions {
  max: number; // lines held; default 5,000
  page: number; // lines per load; default 2,000
  margin: number; // load when the reader is this close to an edge; default 1,000
}

const LAST = Number.MAX_SAFE_INTEGER;

export class LogWindow {
  private start = 0; // seq of the window's first line
  private end = 0; // seq after its last line
  private live = true; // live batches append to the window
  private following = true; // keep the newest line in view
  private first = 0;
  private total = 0;
  private markers = new Map<number, StoredMarker[]>();
  private vp: LogViewport = { first: 0, last: 0, count: 0, atEnd: true };
  private lastTop = -1;
  private gen = 0; // bumped by jumps; loads for an older generation are dropped
  private loading = false;
  private opts: WindowOptions;

  constructor(
    private view: WindowView,
    private pager: Pager,
    private render: Render,
    private markerText: (m: StoredMarker) => string,
    private changed: (s: WindowState) => void = () => {},
    opts: Partial<WindowOptions> = {},
  ) {
    this.opts = { max: 5000, page: 2000, margin: 1000, ...opts };
  }

  get size() {
    return this.end - this.start;
  }

  state(): WindowState {
    const top = this.size === 0 ? -1 : this.start + Math.min(this.vp.first, this.size - 1);
    return {
      top,
      start: this.start,
      first: this.first,
      total: this.total,
      following: this.following,
      live: this.live,
      atFirst: this.start <= this.first && this.vp.first === 0,
    };
  }

  /** Lines and markers that arrived live. */
  onBatch(b: LineBatch) {
    this.first = b.first;
    this.total = b.total;
    this.addMarkers(b.markers);
    // Lines already loaded from the store come again live: skip them.
    const lines = (b.lines ?? []).filter((l) => l.n >= this.end);
    const skipped = b.skipped ? [`${b.skipped.toLocaleString()} lines not shown live (output too fast); scroll up to load them`] : [];
    if (this.live && lines.length > 0) {
      if (this.size === 0) {
        this.setWindow(lines, 'end', skipped);
      } else if (lines[0].n > this.end) {
        // A gap: lines came faster than the UI is sent them.
        if (this.following) {
          this.gen++; // drop loads for the old window
          this.setWindow(lines, 'end', skipped);
        } else {
          this.live = false; // the reader is elsewhere; scrolling down loads them
        }
      } else if (!this.following && this.size + lines.length > this.opts.max) {
        this.live = false; // do not trim lines under the reader
      } else {
        this.view.append(lines.map((l) => this.renderLine(l)));
        this.end = lines[lines.length - 1].n + 1;
        this.trimTo('top');
      }
    }
    if (this.live && this.following && lines.length > 0) this.view.scrollToEnd();
    this.notify();
  }

  /** The reader scrolled, or the view changed size. */
  onViewport(v: LogViewport) {
    this.vp = v;
    const top = this.start + v.first;
    if (v.atEnd && this.live) this.following = true;
    else if (!v.atEnd && this.lastTop >= 0 && top < this.lastTop) this.following = false; // scrolled up
    this.lastTop = top;
    // While following, the reader is at the end: a report of the top (e.g.
    // before a jump to the end is drawn) must not load older lines.
    if (!this.following && this.size > 0 && v.first < this.opts.margin && this.start > this.first) void this.loadOlder();
    else if (!this.live && this.size > 0 && v.count - 1 - v.last < this.opts.margin) void this.loadNewer();
    else if (!this.live && this.size === 0) void this.loadNewer();
    this.notify();
  }

  /** The reader scrolled up by hand: stop following until they are back at the end. */
  onScrollUp() {
    if (!this.following) return;
    this.following = false;
    this.notify();
  }

  /** Shows the newest lines and follows them. */
  async jumpToLatest() {
    this.following = true;
    if (this.live) {
      this.view.scrollToEnd();
      this.notify();
      return;
    }
    const gen = ++this.gen;
    const page = await this.pager(LAST, -this.opts.page);
    if (gen !== this.gen) return;
    this.setWindow(page.lines ?? [], 'end', [], page.markers);
    this.catchUp(page.atEnd);
  }

  /** Shows the oldest stored lines. */
  async jumpToFirst() {
    this.following = false;
    const gen = ++this.gen;
    const page = await this.pager(0, this.opts.page);
    if (gen !== this.gen) return;
    this.setWindow(page.lines ?? [], 0, [], page.markers);
    this.catchUp(page.atEnd);
  }

  private async loadOlder() {
    if (this.loading) return;
    this.loading = true;
    const gen = this.gen;
    try {
      const page = await this.pager(this.start - 1, -this.opts.page);
      if (gen !== this.gen) return;
      this.addMarkers(page.markers);
      const lines = (page.lines ?? []).filter((l) => l.n < this.start);
      if (lines.length === 0 || lines[lines.length - 1].n !== this.start - 1) return;
      // The line that was first may now have notes from the page's markers.
      this.view.prepend(lines.map((l) => this.renderLine(l)));
      this.start = lines[0].n;
      if (this.trimTo('bottom') > 0) this.live = false;
    } finally {
      if (gen === this.gen) this.loading = false;
      this.notify();
    }
  }

  private async loadNewer() {
    if (this.loading || this.live) return;
    this.loading = true;
    const gen = this.gen;
    try {
      const page = await this.pager(this.end, this.opts.page);
      if (gen !== this.gen) return;
      this.addMarkers(page.markers);
      const lines = (page.lines ?? []).filter((l) => l.n >= this.end);
      if (lines.length > 0 && lines[0].n === this.end) {
        if (this.size === 0) this.start = lines[0].n;
        this.view.append(lines.map((l) => this.renderLine(l)));
        this.end = lines[lines.length - 1].n + 1;
        this.trimTo('top');
      } else if (lines.length > 0) {
        // The store dropped what came next (size cap): start over there.
        this.setWindow(lines, 0, []);
      }
      this.loading = false;
      this.catchUp(page.atEnd);
    } finally {
      if (gen === this.gen) this.loading = false;
      this.notify();
    }
  }

  /** After a load that reached the store's end: go live once nothing newer is missing. */
  private catchUp(atEnd: boolean) {
    if (!atEnd) {
      this.live = false;
    } else if (this.end >= this.total) {
      this.live = true;
      if (this.following) this.view.scrollToEnd();
    } else {
      this.live = false; // a batch arrived meanwhile
      void this.loadNewer();
    }
    this.notify();
  }

  private setWindow(lines: StoredLine[], anchor: number | 'end', notes: string[], markers?: StoredMarker[] | null) {
    this.addMarkers(markers);
    if (lines.length > this.opts.max) lines = lines.slice(lines.length - this.opts.max);
    const rendered = lines.map((l) => this.renderLine(l));
    if (rendered.length > 0 && notes.length > 0) rendered[0] = { ...rendered[0], notes: [...notes, ...(rendered[0].notes ?? [])] };
    this.view.replace(rendered, anchor);
    this.start = lines.length > 0 ? lines[0].n : this.end;
    this.end = lines.length > 0 ? lines[lines.length - 1].n + 1 : this.end;
    // lastTop is a seq, so it stays meaningful: scrolling up right after a
    // replacement still pauses following.
    this.loading = false;
  }

  /** Trims the window to max lines from one end; returns how many. */
  private trimTo(from: 'top' | 'bottom'): number {
    const over = this.size - this.opts.max;
    if (over <= 0) return 0;
    this.view.trim(from, over);
    if (from === 'top') this.start += over;
    else this.end -= over;
    return over;
  }

  private addMarkers(ms?: StoredMarker[] | null) {
    for (const m of ms ?? []) {
      const list = this.markers.get(m.n) ?? [];
      if (list.some((x) => x.s === m.s && x.k === m.k)) continue;
      list.push(m);
      this.markers.set(m.n, list);
      // A marker for a line already shown (from a page) is added to it.
      if (m.n >= this.start && m.n < this.end) this.view.addNotes(m.n - this.start, [this.markerText(m)]);
    }
    // Markers before the store's first line are gone with their lines.
    if (this.markers.size > 1000) {
      for (const n of this.markers.keys()) if (n < this.first) this.markers.delete(n);
    }
  }

  private renderLine(l: StoredLine): LogLine {
    return this.render(l, (this.markers.get(l.n) ?? []).map((m) => this.markerText(m)));
  }

  private notify() {
    this.changed(this.state());
  }
}
