import { describe, expect, it } from 'vitest';
import type { LogLine } from '../editor/types';
import { LogWindow, type LinePage, type StoredLine, type StoredMarker, type WindowView } from './window';

/** A fake view holding the lines' texts. */
class FakeView implements WindowView {
  lines: LogLine[] = [];
  scrolledToEnd = 0;
  append(l: LogLine[]) {
    this.lines.push(...l);
  }
  prepend(l: LogLine[]) {
    this.lines.unshift(...l);
  }
  trim(from: 'top' | 'bottom', n: number) {
    if (from === 'top') this.lines.splice(0, n);
    else this.lines.splice(this.lines.length - n, n);
  }
  replace(l: LogLine[]) {
    this.lines = [...l];
  }
  addNotes(i: number, notes: string[]) {
    this.lines[i] = { ...this.lines[i], notes: [...(this.lines[i].notes ?? []), ...notes] };
  }
  scrollToEnd() {
    this.scrolledToEnd++;
  }
  seqs(): number[] {
    return this.lines.map((l) => Number(l.text));
  }
}

/** A fake line store with the same paging rules as Go's store.Read. */
class FakeStore {
  first = 0;
  total = 0;
  markers: StoredMarker[] = [];
  calls = 0;
  line(n: number): StoredLine {
    return { n, s: n % 2, t: '2026-12-25T10:00:00Z', x: String(n) };
  }
  add(n: number): StoredLine[] {
    const out = [];
    for (let i = 0; i < n; i++) out.push(this.line(this.total++));
    return out;
  }
  async read(from: number, count: number): Promise<LinePage> {
    this.calls++;
    let start: number, end: number;
    if (count > 0) {
      start = Math.max(from, this.first);
      end = Math.min(start + count, this.total);
    } else {
      if (from < this.first) return { lines: [], atStart: true, atEnd: this.first >= this.total };
      end = Math.min(from + 1, this.total);
      start = Math.max(this.first, end + count);
    }
    start = Math.min(start, end);
    const lines = [];
    for (let n = start; n < end; n++) lines.push(this.line(n));
    return {
      lines,
      markers: this.markers.filter((m) => m.n >= start && m.n < end),
      atStart: start <= this.first,
      atEnd: end >= this.total,
    };
  }
}

const opts = { max: 50, page: 20, margin: 10 };

function setup() {
  const view = new FakeView();
  const store = new FakeStore();
  const w = new LogWindow(
    view,
    (f, c) => store.read(f, c),
    (l, notes) => ({ text: l.x, notes: notes.length ? notes : undefined }),
    (m) => `${m.k} ${m.s}`,
    () => {},
    opts,
  );
  /** Sends n new lines live, as a batch would. */
  const live = (n: number, skipped = 0, markers: StoredMarker[] = []) => {
    const lines = store.add(n + skipped).slice(skipped);
    w.onBatch({ lines, skipped, markers, first: store.first, total: store.total });
  };
  /** Scrolls so that line index first is at the top of a 10-line screen. */
  const scroll = (first: number) => {
    const count = view.lines.length;
    const last = Math.min(count - 1, first + 9);
    w.onViewport({ first, last, count, atEnd: last === count - 1 });
  };
  const flush = () => new Promise((r) => setTimeout(r, 0));
  return { view, store, w, live, scroll, flush };
}

function range(a: number, b: number): number[] {
  return Array.from({ length: b - a }, (_, i) => a + i);
}

describe('LogWindow', () => {
  it('appends live lines and keeps at most max while following', () => {
    const { view, w, live } = setup();
    live(30);
    live(30);
    expect(view.seqs()).toEqual(range(10, 60));
    expect(w.state()).toMatchObject({ following: true, live: true, total: 60 });
    expect(view.scrolledToEnd).toBe(2);
  });

  it('loads older lines near the top and trims the bottom', async () => {
    const { view, w, live, scroll, flush } = setup();
    live(100); // a batch beyond max: the window keeps the newest 50
    expect(view.seqs()).toEqual(range(50, 100));
    scroll(30); // the reader scrolls up
    scroll(5); // near the top
    await flush();
    expect(view.seqs()).toEqual(range(30, 80));
    expect(w.state()).toMatchObject({ following: false, live: false, top: 35 });
    // A live batch now does not touch the window.
    live(5);
    expect(view.seqs()).toEqual(range(30, 80));
  });

  it('loads newer lines when scrolled back down and goes live at the end', async () => {
    const { view, w, live, scroll, flush } = setup();
    live(100);
    scroll(30);
    scroll(5);
    await flush();
    live(10); // lines 100..109 arrive while the reader is up
    for (let i = 0; i < 5 && !w.state().live; i++) {
      scroll(view.lines.length - 10); // the bottom of the window
      await flush();
    }
    expect(w.state().live).toBe(true);
    expect(view.seqs()).toEqual(range(60, 110));
    // Following resumes at the bottom, and new lines append again.
    scroll(view.lines.length - 10);
    expect(w.state().following).toBe(true);
    live(3);
    expect(view.seqs()).toEqual(range(63, 113));
  });

  it('does not load older lines while following', async () => {
    const { view, w, live, store, flush } = setup();
    live(10, 200); // a gap: the window is replaced, scrolled to the end
    // The view reports its top before the scroll to the end is drawn.
    w.onViewport({ first: 0, last: 9, count: 10, atEnd: false });
    await flush();
    expect(store.calls).toBe(0);
    expect(view.seqs()).toEqual(range(200, 210));
    expect(w.state()).toMatchObject({ following: true, live: true });
  });

  it('pauses following when the reader scrolls up between replacements', () => {
    const { view, w, live, scroll } = setup();
    live(50, 100); // too fast: every batch replaces the window
    scroll(40); // at the end
    live(50, 100); // the window moves far ahead of where the reader was
    w.onScrollUp(); // the reader scrolls up by hand
    scroll(30);
    expect(w.state().following).toBe(false);
    const before = view.seqs();
    live(50, 100);
    expect(view.seqs()).toEqual(before);
    expect(w.state().live).toBe(false);
  });

  it('does not trim lines under a reader who is not following', () => {
    const { view, w, live, scroll } = setup();
    live(40);
    scroll(20);
    scroll(10); // scrolled up: not following
    live(5);
    expect(view.seqs()).toEqual(range(0, 45));
    live(10); // would exceed max
    expect(view.seqs()).toEqual(range(0, 45));
    expect(w.state().live).toBe(false);
  });

  it('replaces the window when lines were skipped live', () => {
    const { view, w, live } = setup();
    live(20);
    live(10, 500);
    expect(view.seqs()).toEqual(range(520, 530));
    expect(view.lines[0].notes?.[0]).toMatch(/^500 lines not shown live/);
    expect(w.state()).toMatchObject({ live: true, following: true, total: 530 });
  });

  it('jumps to the first line and back to the latest', async () => {
    const { view, w, live, store, flush } = setup();
    live(30);
    store.add(70); // stored, then sent while not live
    await w.jumpToFirst();
    expect(view.seqs()).toEqual(range(0, 20));
    expect(w.state()).toMatchObject({ following: false, live: false });
    await w.jumpToLatest();
    await flush();
    expect(view.seqs()).toEqual(range(80, 100));
    expect(w.state()).toMatchObject({ following: true, live: true });
  });

  it('catches up when a batch arrives during a load', async () => {
    const { view, w, store, live, flush } = setup();
    live(30);
    await w.jumpToFirst();
    // The batch is counted, but its lines are not shown while not live.
    live(5);
    store.add(0);
    await w.jumpToLatest();
    await flush();
    expect(view.seqs()).toEqual(range(15, 35));
    // The same lines arriving live again are not shown twice.
    w.onBatch({ lines: [store.line(33), store.line(34)], first: 0, total: 35 });
    live(2);
    expect(view.seqs()).toEqual(range(15, 37));
  });

  it('shows markers as notes above their line', async () => {
    const { view, w, live, store, scroll, flush } = setup();
    live(10, 0, [{ n: 5, s: 1, k: 'restarted' }]);
    expect(view.lines[5].notes).toEqual(['restarted 1']);
    // A marker before the next line is shown once that line arrives.
    live(0, 0, [{ n: 10, s: 0, k: 'resumed' }]);
    live(1);
    expect(view.lines[10].notes).toEqual(['resumed 0']);
    // Markers come back with pages too.
    store.markers = [{ n: 5, s: 1, k: 'restarted' }];
    live(80);
    scroll(20);
    scroll(0);
    await flush();
    scroll(0);
    await flush();
    const i = view.seqs().indexOf(5);
    expect(i).toBeGreaterThanOrEqual(0);
    expect(view.lines[i].notes).toEqual(['restarted 1']);
    expect(w.state().first).toBe(0);
  });

  it('stops loading older lines at the store’s first line', async () => {
    const { view, w, live, store, scroll, flush } = setup();
    live(100);
    store.first = 45; // the size cap dropped older lines
    w.onBatch({ lines: [], first: 45, total: 100 });
    scroll(20);
    scroll(0);
    await flush();
    expect(view.seqs()[0]).toBe(45);
    const calls = store.calls;
    scroll(0);
    await flush();
    expect(store.calls).toBe(calls);
    expect(w.state().atFirst).toBe(true);
  });
});
