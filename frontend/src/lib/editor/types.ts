// The contract every code editor implementation follows. The rest of the app
// uses CodeEditor.svelte and these types only, never an editor library.

export type CodeLanguage = 'yaml' | 'text' | 'log';

export interface CodeEditorProps {
  /** The document. Ignored for language 'log', which is driven by LogViewHandle. */
  value: string;
  language: CodeLanguage;
  readOnly: boolean;
  onChange?: (value: string) => void;
  /** Language 'log': receives the handle once the view exists. */
  onLogView?: (handle: LogViewHandle) => void;
}

/** One line of a log view. Prefix, time and notes are shown beside the text, not in it. */
export interface LogLine {
  text: string;
  /** Shown before the text, e.g. "web-7d9f-x2 app". */
  prefix?: string;
  /** Picks the prefix colour, so lines of one source share it. */
  prefixColor?: number;
  /** Shown before the text when timestamps are on. */
  time?: string;
  /** Notes shown on their own row above the line, e.g. "web-1/app restarted". */
  notes?: string[];
}

/** What the reader sees of a log view. Indexes are into the view's lines. */
export interface LogViewport {
  first: number; // first visible line
  last: number; // last visible line
  count: number; // lines in the view
  atEnd: boolean; // scrolled to the bottom
}

export interface LogViewOptions {
  wrap: boolean;
  timestamps: boolean;
  prefixes: boolean;
  /** Line number shown for line index 0; the rest follow. 0 hides line numbers. */
  firstLineNumber: number;
}

/**
 * A windowed log document: lines are added and removed at either end, and
 * the line under the reader stays put.
 */
export interface LogViewHandle {
  append(lines: LogLine[]): void;
  /** Adds lines at the top, keeping the scroll position on the same line. */
  prepend(lines: LogLine[]): void;
  /** Removes n lines from one end, keeping the scroll position on the same line. */
  trim(from: 'top' | 'bottom', n: number): void;
  /** Replaces every line and scrolls line anchor to the top ('end': to the bottom). */
  replace(lines: LogLine[], anchor: number | 'end'): void;
  /** Adds notes above an existing line. */
  addNotes(index: number, notes: string[]): void;
  setOptions(o: LogViewOptions): void;
  scrollToEnd(): void;
  /** Called when the visible lines change (scrolling, resizing, new lines). */
  onViewport(cb: (v: LogViewport) => void): void;
  /** Called when the reader scrolls up by hand (wheel, keys, scrollbar). */
  onScrollUp(cb: () => void): void;
}
