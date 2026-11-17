// Connects the page to the engine: one event stream, one slow poll, and the
// actions the controls call.

import { useEffect, useMemo, useRef, useState } from 'react';
import { api, ApiError, type EngineEvent, type EngineState, type WorkloadConfig } from './api';
import { Scene } from './scene';

export type Link = 'connecting' | 'live' | 'down';

export interface Sample {
  writes: number; // per second
  reads: number;
  tables: number;
  skipped: number; // share of table visits a Bloom filter avoided, 0..1, or NaN
  blockReads: number; // block reads per get, or NaN
  writeAmp: number;
  spaceAmp: number;
}

export const HISTORY = 120; // samples kept; at one every half second, a minute

export interface Engine {
  scene: Scene;
  state: EngineState | null;
  link: Link;
  history: Sample[];
  /** Runs an action against the engine and refreshes afterwards. Errors are returned, not thrown. */
  run: <T>(fn: () => Promise<T>) => Promise<{ ok: true; value: T } | { ok: false; error: ApiError }>;
  setWorkload: (cfg: WorkloadConfig) => Promise<void>;
  resync: () => void;
}

const POLL_MS = 500;

export function useEngine(): Engine {
  const scene = useMemo(() => {
    const sc = new Scene();
    if (import.meta.env.DEV) (window as unknown as { __scene: Scene }).__scene = sc;
    return sc;
  }, []);
  const [state, setState] = useState<EngineState | null>(null);
  const [link, setLink] = useState<Link>('connecting');
  const [history, setHistory] = useState<Sample[]>([]);

  const prev = useRef<{ st: EngineState; at: number } | null>(null);
  const fullNext = useRef(true);
  const busy = useRef(false);

  const refresh = useRef(async () => {});
  refresh.current = async () => {
    if (busy.current) return;
    busy.current = true;
    const full = fullNext.current || scene.wantsSync === 'full';
    try {
      const st = await api.state(full);
      const now = performance.now();
      if (full) fullNext.current = false;
      scene.wantsSync = false;

      const p = prev.current;
      // Events were lost somewhere between the engine and here, so the picture
      // may have drifted. Take everything from the server next time.
      if (p && (st.eventsDropped > p.st.eventsDropped || st.viewerDropped > p.st.viewerDropped)) {
        fullNext.current = true;
      }
      scene.sync(st, now, full);

      if (p && st.uptimeMs > p.st.uptimeMs) {
        const secs = (now - p.at) / 1000;
        const d = (k: keyof EngineState['counts']) => (st.counts[k] ?? 0) - (p.st.counts[k] ?? 0);
        const rejects = d('bloom_reject');
        const fp = d('probe_miss');
        const hits = st.totals.readsTable - p.st.totals.readsTable;
        const reads = d('read');
        const visits = rejects + fp + hits;
        const sample: Sample = {
          writes: d('wal_append') / secs,
          reads: reads / secs,
          tables: st.tables.length,
          skipped: visits > 0 ? rejects / visits : NaN,
          blockReads: reads > 0 ? (fp + hits) / reads : NaN,
          writeAmp: st.logicalBytes > 0 ? (st.totals.walBytes + st.totals.sstBytes) / st.logicalBytes : NaN,
          spaceAmp: st.liveBytes > 0 ? (st.sstBytes + st.walBytes) / st.liveBytes : NaN,
        };
        setHistory((h) => (h.length >= HISTORY ? [...h.slice(h.length - HISTORY + 1), sample] : [...h, sample]));
      }
      prev.current = { st, at: now };
      setState(st);
      setLink('live');
    } catch {
      setLink('down');
      fullNext.current = true;
    } finally {
      busy.current = false;
    }
  };

  useEffect(() => {
    let closed = false;
    const es = new EventSource('/api/events');
    es.onopen = () => {
      // A new stream means a gap of unknown length. Start from the truth.
      fullNext.current = true;
      void refresh.current();
    };
    es.onmessage = (m) => {
      const now = performance.now();
      const batch = JSON.parse(m.data as string) as EngineEvent[];
      for (const e of batch) scene.apply(e, now);
      if (scene.wantsSync) void refresh.current();
    };
    es.onerror = () => {
      if (!closed) setLink('down');
    };
    const timer = window.setInterval(() => void refresh.current(), POLL_MS);
    void refresh.current();
    return () => {
      closed = true;
      es.close();
      window.clearInterval(timer);
    };
  }, [scene]);

  const engine = useMemo<Engine>(
    () => ({
      scene,
      state,
      link,
      history,
      run: async (fn) => {
        try {
          const value = await fn();
          void refresh.current();
          return { ok: true, value };
        } catch (err) {
          const error = err instanceof ApiError ? err : new ApiError(String(err), 0);
          return { ok: false, error };
        }
      },
      setWorkload: async (cfg) => {
        try {
          await api.workload(cfg);
        } finally {
          void refresh.current();
        }
      },
      resync: () => {
        fullNext.current = true;
        void refresh.current();
      },
    }),
    [scene, state, link, history],
  );
  return engine;
}
