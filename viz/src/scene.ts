// The picture's model: everything the canvas draws, built from the engine's
// event stream and corrected against the server's state.
//
// It is a plain mutable object, not React state. Events arrive thousands of
// times a second and the canvas redraws every frame; routing either through
// React would be the bottleneck. React reads it on a slow timer instead.

import type { EngineEvent, EngineState, TableInfo } from './api';
import { bytes, int, tableLabel } from './format';

export interface MemTick {
  num: number;
  del: boolean;
  born: number;
}

export interface TableRow extends TableInfo {
  lo: number; // numeric position of `first` on the key axis
  hi: number;
  y: number; // drawn position, eased toward its slot
  placed: boolean; // false until it has been given a first position
  born: number;
  dying: number; // time it started to disappear, or 0
  flash: number; // time of the last read hit, for a brief glow
  compacting: boolean;
}

export type MarkKind = 'reject' | 'falsePositive';

export interface Probe {
  key: string;
  num: number;
  t0: number;
  marks: { table: string; kind: MarkKind }[];
  end: 'memtable' | 'miss' | string; // or the name of the table that answered
  tombstone: boolean;
}

export interface FlushAnim {
  t0: number;
  table: string;
  ticks: { num: number; del: boolean }[];
}

export interface ReadTrace {
  key: string;
  end: 'memtable' | 'miss' | string;
  tombstone: boolean;
  rejects: number;
  falsePositives: number;
  at: number;
}

export interface LogEntry {
  id: number;
  at: Date;
  tone: 'flush' | 'recover' | 'compact' | 'info';
  text: string;
}

const MAX_PROBES = 36;
const MAX_LOG = 50;
const MAX_MEM_TICKS = 6000;

export class Scene {
  memLimit = 0;
  memBytes = 0;
  walBytes = 0;
  mem = new Map<string, MemTick>();
  tables: TableRow[] = [];
  probes: Probe[] = [];
  flushes: FlushAnim[] = [];
  log: LogEntry[] = [];
  logVersion = 0;

  /** Set when anything changed; the renderer clears it after drawing. */
  dirty = true;
  /** Time of the latest append, for the flash at the head of the log. */
  walPulse = 0;
  /** Asked for by events that change the table list; the engine hook obliges. */
  wantsSync: false | 'tables' | 'full' = false;

  private lo: string | null = null;
  private hi: string | null = null;
  private prefix = 0;
  private loNum = 0;
  private hiNum = 1;
  private pending = new Map<string, Probe['marks']>();
  private byName = new Map<string, TableRow>();
  private traceWaiters = new Map<string, ((t: ReadTrace) => void)[]>();
  private nextLogId = 1;
  /** The lowest and highest character seen at each position of a key. */
  private ranges: { min: number; max: number }[] = [];

  // ------------------------------------------------------------ key axis

  /** Lowest and highest key ever written, the two ends of the axis. */
  get axis(): { lo: string; hi: string } | null {
    return this.lo === null || this.hi === null ? null : { lo: this.lo, hi: this.hi };
  }

  /** Where a key sits on the axis, 0 to 1. Keys outside it are clamped. */
  pos(num: number): number {
    if (this.hiNum === this.loNum) return 0.5;
    const p = (num - this.loNum) / (this.hiNum - this.loNum);
    return p < 0 ? 0 : p > 1 ? 1 : p;
  }

  /**
   * A key as a number, so it can be placed on an axis.
   *
   * Reading the bytes as one big base-256 number keeps the order but bunches
   * everything up: in "k000000".."k001999" the digits only use ten of the 256
   * values, so keys would crowd into a sliver at each end. Instead each
   * position is scaled to the range of characters actually seen there, which
   * spreads decimal keys evenly and still never puts two keys out of order.
   *
   * Keys usually share a long prefix ("user:0001"); the prefix common to both
   * ends of the axis says nothing about position and is skipped.
   */
  keyNum(key: string): number {
    let n = 0;
    // A character outside the range seen at its position puts the key past one
    // end of the axis, whatever follows it: +1 pins the rest high, -1 low.
    let out = 0;
    for (let i = this.prefix; i < this.prefix + POSITIONS; i++) {
      const r = this.ranges[i];
      const radix = r ? r.max - r.min + 2 : 2;
      let digit = 0; // 0 is "the key ended here", which sorts before any character
      if (out > 0) digit = radix - 1;
      else if (out === 0 && r) {
        const c = key.charCodeAt(i);
        if (!Number.isNaN(c)) {
          if (c > r.max) {
            out = 1;
            digit = radix - 1;
          } else if (c < r.min) {
            out = -1;
          } else {
            digit = c - r.min + 1;
          }
        }
      }
      n = n * radix + digit;
    }
    return n;
  }

  private noteKey(key: string): void {
    let changed = false;
    if (this.lo === null || key < this.lo) {
      this.lo = key;
      changed = true;
    }
    if (this.hi === null || key > this.hi) {
      this.hi = key;
      changed = true;
    }
    const end = Math.min(key.length, TRACKED);
    for (let i = 0; i < end; i++) {
      const c = key.charCodeAt(i);
      const r = this.ranges[i];
      if (!r) {
        this.ranges[i] = { min: c, max: c };
        changed = true;
      } else if (c < r.min || c > r.max) {
        r.min = Math.min(r.min, c);
        r.max = Math.max(r.max, c);
        // A wider range only matters where positions are being read.
        if (i >= this.prefix && i < this.prefix + POSITIONS) changed = true;
      }
    }
    if (changed) this.rebound();
  }

  /** The axis moved: every cached position is stale. */
  private rebound(): void {
    const lo = this.lo ?? '';
    const hi = this.hi ?? '';
    let p = 0;
    while (p < lo.length && p < hi.length && lo[p] === hi[p]) p++;
    this.prefix = p;
    this.loNum = this.keyNum(lo);
    this.hiNum = this.keyNum(hi);
    for (const [k, tick] of this.mem) tick.num = this.keyNum(k);
    for (const t of this.tables) {
      t.lo = this.keyNum(t.first);
      t.hi = this.keyNum(t.last);
    }
    for (const pr of this.probes) pr.num = this.keyNum(pr.key);
    for (const f of this.flushes) f.ticks = []; // positions are meaningless now
  }

  // ------------------------------------------------------------ events

  apply(e: EngineEvent, now: number): void {
    this.dirty = true;
    switch (e.kind) {
      case 'wal_append':
        this.walBytes += e.bytes ?? 0;
        this.walPulse = now;
        break;

      case 'memtable_write': {
        if (!e.key) break;
        this.noteKey(e.key);
        const tick = this.mem.get(e.key);
        if (tick) {
          tick.del = e.op === 'del';
          tick.born = now;
        } else if (this.mem.size < MAX_MEM_TICKS) {
          this.mem.set(e.key, { num: this.keyNum(e.key), del: e.op === 'del', born: now });
        }
        this.memBytes = e.bytes ?? this.memBytes;
        break;
      }

      case 'memtable_flush': {
        const ticks: FlushAnim['ticks'] = [];
        for (const t of this.mem.values()) ticks.push({ num: t.num, del: t.del });
        this.flushes.push({ t0: now, table: e.table ?? '', ticks });
        this.mem.clear();
        this.memBytes = 0;
        break;
      }

      case 'sstable_created': {
        if (!e.table) break;
        const flush = this.flushes.find((f) => f.table === e.table);
        if (flush) {
          // A flush truncates the log once the table is durable.
          this.walBytes = 0;
          this.say('flush', `Flushed ${int(e.count ?? 0)} keys to ${tableLabel(e.table)} (${bytes(e.bytes ?? 0)}), then truncated the log.`);
        }
        if (e.first) this.noteKey(e.first);
        if (e.last) this.noteKey(e.last);
        if (!this.byName.has(e.table)) {
          const row = this.makeRow(
            {
              name: e.table,
              bytes: e.bytes ?? 0,
              blocks: 0,
              entries: e.count ?? 0,
              tombstones: flush ? flush.ticks.filter((t) => t.del).length : 0,
              first: e.first ?? '',
              last: e.last ?? '',
            },
            now,
          );
          this.tables.unshift(row);
          this.byName.set(row.name, row);
        }
        this.wantsSync ||= 'tables';
        break;
      }

      case 'sstable_removed': {
        const row = e.table ? this.byName.get(e.table) : undefined;
        if (row && !row.dying) row.dying = now;
        this.wantsSync ||= 'tables';
        break;
      }

      case 'compaction_start': {
        const names = e.tables ?? [];
        for (const n of names) {
          const row = this.byName.get(n);
          if (row) row.compacting = true;
        }
        this.say('compact', names.length ? `Compaction started on ${names.length} tables.` : 'Compaction started.');
        break;
      }

      case 'compaction_end':
        for (const t of this.tables) t.compacting = false;
        this.say('compact', 'Compaction finished.');
        this.wantsSync ||= 'tables';
        break;

      case 'bloom_reject':
      case 'probe_miss': {
        if (!e.key || !e.table) break;
        if (this.pending.size > 4000) this.pending.clear(); // reads whose end we never saw
        let marks = this.pending.get(e.key);
        if (!marks) this.pending.set(e.key, (marks = []));
        marks.push({ table: e.table, kind: e.kind === 'bloom_reject' ? 'reject' : 'falsePositive' });
        break;
      }

      case 'read': {
        if (!e.key) break;
        const marks = this.pending.get(e.key) ?? [];
        this.pending.delete(e.key);
        const end = e.detail ?? 'miss';
        const tombstone = e.op === 'del';
        const waiters = this.traceWaiters.get(e.key);
        // At a few hundred reads a second, drawing every one buries the
        // picture. Past a readable number on screen the rest are counted in
        // the metrics but not drawn. A read someone asked for by hand always is.
        if (waiters || this.probes.length < MAX_PROBES) {
          this.probes.push({ key: e.key, num: this.keyNum(e.key), t0: now, marks, end, tombstone });
          const row = this.byName.get(end);
          if (row) row.flash = now;
        }

        if (waiters) {
          this.traceWaiters.delete(e.key);
          const trace: ReadTrace = {
            key: e.key,
            end,
            tombstone,
            rejects: marks.filter((m) => m.kind === 'reject').length,
            falsePositives: marks.filter((m) => m.kind === 'falsePositive').length,
            at: now,
          };
          for (const w of waiters) w(trace);
        }
        break;
      }

      case 'wal_replay':
        if (e.count) {
          this.say('recover', `Opened the store and replayed ${int(e.count)} writes from the log (${bytes(e.bytes ?? 0)}) to rebuild the memtable.`);
        } else {
          this.say('recover', 'Opened the store. The log was empty, so there was nothing to replay.');
        }
        this.wantsSync = 'full';
        break;

      case 'wal_truncate':
        this.say('recover', `Found a half-written record at the end of the log and cut it off at byte ${int(e.bytes ?? 0)}.`);
        break;
    }
  }

  /** Resolves with how the next read of `key` was answered, or null if the event never came. */
  waitForTrace(key: string, timeoutMs = 800): Promise<ReadTrace | null> {
    return new Promise((resolve) => {
      let done = false;
      const finish = (t: ReadTrace | null) => {
        if (done) return;
        done = true;
        resolve(t);
      };
      const list = this.traceWaiters.get(key) ?? [];
      list.push(finish);
      this.traceWaiters.set(key, list);
      setTimeout(() => {
        const l = this.traceWaiters.get(key);
        if (l) {
          const rest = l.filter((w) => w !== finish);
          if (rest.length) this.traceWaiters.set(key, rest);
          else this.traceWaiters.delete(key);
        }
        finish(null);
      }, timeoutMs);
    });
  }

  say(tone: LogEntry['tone'], text: string): void {
    this.log.unshift({ id: this.nextLogId++, at: new Date(), tone, text });
    if (this.log.length > MAX_LOG) this.log.length = MAX_LOG;
    this.logVersion++;
  }

  // ------------------------------------------------------------ server state

  /**
   * Correct the picture against the server. The table list is always taken
   * from it, because only the engine knows the true order. The memtable and
   * log are taken only on a full sync; between those, events keep them fresher
   * than a poll can.
   */
  sync(st: EngineState, now: number, full: boolean): void {
    this.dirty = true;
    this.memLimit = st.memLimit;

    // A full sync rebuilds the axis from what the store holds now, so a store
    // that was wiped (from here or from another tab) does not keep its old ends.
    if (full) {
      this.lo = this.hi = null;
      this.ranges = [];
      this.prefix = 0;
    }
    for (const t of st.tables) {
      if (t.first) this.noteKey(t.first);
      if (t.last) this.noteKey(t.last);
    }
    if (full && st.mem) for (const m of st.mem) this.noteKey(m.k);

    const next: TableRow[] = [];
    const seen = new Set<string>();
    for (const info of st.tables) {
      seen.add(info.name);
      let row = this.byName.get(info.name);
      if (row) {
        Object.assign(row, info);
        row.lo = this.keyNum(info.first);
        row.hi = this.keyNum(info.last);
        row.dying = 0;
      } else {
        row = this.makeRow(info, full ? 0 : now);
      }
      next.push(row);
    }
    // Tables the server no longer has fade out in place, then leave.
    for (let i = 0; i < this.tables.length; i++) {
      const old = this.tables[i]!;
      if (seen.has(old.name)) continue;
      if (!old.dying) old.dying = now;
      next.splice(Math.min(i, next.length), 0, old);
    }
    this.tables = next;
    this.byName = new Map(next.map((r) => [r.name, r]));

    if (full) {
      this.memBytes = st.memBytes;
      this.walBytes = st.walBytes;
      this.mem.clear();
      for (const m of st.mem ?? []) {
        this.mem.set(m.k, { num: this.keyNum(m.k), del: !!m.d, born: 0 });
      }
      this.flushes = [];
    }
  }

  /** Forget everything, for a store that was wiped. */
  clear(): void {
    this.mem.clear();
    this.tables = [];
    this.byName.clear();
    this.probes = [];
    this.flushes = [];
    this.pending.clear();
    this.memBytes = 0;
    this.walBytes = 0;
    this.lo = this.hi = null;
    this.ranges = [];
    this.prefix = 0;
    this.loNum = 0;
    this.hiNum = 1;
    this.dirty = true;
  }

  /** Drop finished animations. Returns whether anything is still moving. */
  prune(now: number): boolean {
    this.probes = this.probes.filter((p) => now - p.t0 < PROBE_LIFE);
    this.flushes = this.flushes.filter((f) => now - f.t0 < FLUSH_LIFE);
    const before = this.tables.length;
    this.tables = this.tables.filter((t) => !t.dying || now - t.dying < DYING_LIFE);
    if (this.tables.length !== before) this.byName = new Map(this.tables.map((r) => [r.name, r]));
    return this.probes.length > 0 || this.flushes.length > 0;
  }

  get isEmpty(): boolean {
    return this.tables.length === 0 && this.mem.size === 0;
  }

  private makeRow(info: TableInfo, born: number): TableRow {
    return {
      ...info,
      lo: this.keyNum(info.first),
      hi: this.keyNum(info.last),
      y: 0,
      placed: false,
      born,
      dying: 0,
      flash: 0,
      compacting: false,
    };
  }
}

/** How many characters after the shared prefix decide a key's position. */
const POSITIONS = 8;
const TRACKED = 48;

export const PROBE_LIFE = 1100;
export const FLUSH_LIFE = 700;
export const DYING_LIFE = 420;
