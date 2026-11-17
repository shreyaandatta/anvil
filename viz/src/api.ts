// Types and calls for the anvil-viz server (cmd/anvil-viz).

export type EventKind =
  | 'wal_append'
  | 'wal_replay'
  | 'wal_truncate'
  | 'memtable_write'
  | 'memtable_flush'
  | 'sstable_created'
  | 'sstable_removed'
  | 'bloom_reject'
  | 'probe_miss'
  | 'read'
  | 'compaction_start'
  | 'compaction_end';

export interface EngineEvent {
  kind: EventKind;
  t: string;
  seq?: number;
  key?: string;
  op?: 'put' | 'del';
  bytes?: number;
  count?: number;
  table?: string;
  tables?: string[];
  detail?: string;
  first?: string;
  last?: string;
}

export interface TableInfo {
  name: string;
  bytes: number;
  blocks: number;
  entries: number;
  tombstones: number;
  first: string;
  last: string;
}

export type WorkloadMode = 'off' | 'write' | 'sequential' | 'mixed' | 'read' | 'churn' | 'delete';

export interface WorkloadConfig {
  mode: WorkloadMode;
  rate: number;
  keys: number;
  valueSize: number;
}

export interface EngineState {
  dir: string;
  sync: boolean;
  memLimit: number;
  compaction: boolean;
  uptimeMs: number;
  memKeys: number;
  memBytes: number;
  walBytes: number;
  sstBytes: number;
  seq: number;
  flushes: number;
  tables: TableInfo[];
  mem?: { k: string; d?: boolean }[];
  liveKeys: number;
  liveBytes: number;
  logicalBytes: number;
  counts: Partial<Record<EventKind, number>>;
  totals: {
    walBytes: number;
    sstBytes: number;
    readsMemtable: number;
    readsTable: number;
    readsMiss: number;
    readsTombstone: number;
  };
  eventsDropped: number;
  viewerDropped: number;
  workload: WorkloadConfig & { achieved: number; ops: number; errors: number };
}

export class ApiError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly notImplemented = false,
  ) {
    super(message);
  }
}

async function request<T>(path: string, init?: RequestInit): Promise<T> {
  let res: Response;
  try {
    res = await fetch(path, init);
  } catch {
    throw new ApiError('Cannot reach the engine. Is anvil-viz still running?', 0);
  }
  let body: unknown = null;
  try {
    body = await res.json();
  } catch {
    // A non-JSON body is handled by the status check below.
  }
  if (!res.ok) {
    const b = (body ?? {}) as { error?: string; notImplemented?: boolean };
    throw new ApiError(b.error ?? `The engine answered ${res.status}.`, res.status, !!b.notImplemented);
  }
  return body as T;
}

function post<T>(path: string, body?: unknown): Promise<T> {
  return request<T>(path, {
    method: 'POST',
    headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
}

export const api = {
  state: (withMem: boolean) => request<EngineState>(withMem ? '/api/state?mem=1' : '/api/state'),
  put: (key: string, value: string) => post<{ ok: true; micros: number }>('/api/op', { op: 'put', key, value }),
  del: (key: string) => post<{ ok: true; micros: number }>('/api/op', { op: 'del', key }),
  get: (key: string) => post<{ found: boolean; value?: string; micros: number }>('/api/op', { op: 'get', key }),
  scan: (start: string, limit: number) =>
    post<{ pairs: { key: string; value: string }[]; more: boolean; micros: number }>('/api/scan', { start, limit }),
  flush: () => post<{ ok: true }>('/api/flush'),
  compact: () => post<{ ok: true; micros: number }>('/api/compact'),
  restart: (opts?: { sync?: boolean; memtable?: number }) => post<{ ok: true }>('/api/restart', opts ?? {}),
  reset: () => post<{ ok: true }>('/api/reset'),
  workload: (cfg: WorkloadConfig) => post<WorkloadConfig>('/api/workload', cfg),
};
