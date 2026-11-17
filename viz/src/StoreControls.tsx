import { useEffect, useState } from 'react';
import { api } from './api';
import type { Engine } from './engine';

export function StoreControls({ engine }: { engine: Engine }) {
  const st = engine.state;
  const [busy, setBusy] = useState<string | null>(null);
  const [note, setNote] = useState<{ tone: 'ok' | 'err'; text: string } | null>(null);
  const [armed, setArmed] = useState(false);

  // The wipe button asks twice. It disarms on its own if left alone.
  useEffect(() => {
    if (!armed) return;
    const t = window.setTimeout(() => setArmed(false), 4000);
    return () => window.clearTimeout(t);
  }, [armed]);

  const go = async (name: string, fn: () => Promise<unknown>, done: string, after?: () => void) => {
    setBusy(name);
    setNote(null);
    const r = await engine.run(fn);
    setBusy(null);
    if (r.ok) {
      after?.();
      setNote({ tone: 'ok', text: done });
    } else {
      setNote({ tone: 'err', text: r.error.message });
    }
  };

  const off = !st || busy !== null;
  return (
    <section className="panel" aria-labelledby="store-h">
      <div className="panel-head">
        <h2 id="store-h">Store</h2>
      </div>

      <div className="btn-row">
        <button className="btn" disabled={off} onClick={() => void go('flush', api.flush, 'Flushed the memtable to a new table.')}>
          Flush now
        </button>
        <button
          className="btn"
          disabled={off}
          onClick={() => void go('restart', () => api.restart(), 'Closed and reopened. Anything unflushed came back from the log.', engine.resync)}
        >
          Restart
        </button>
        <button className="btn" disabled={off || !st?.compaction} onClick={() => void go('compact', api.compact, 'Compaction finished.')}>
          Compact
        </button>
      </div>
      {st && !st.compaction && (
        <p className="hint">
          Compaction is not written yet. Until it is, tables only pile up: nothing merges them and nothing clears old versions or tombstones.
        </p>
      )}

      <label className="check">
        <input
          type="checkbox"
          checked={st?.sync ?? true}
          disabled={off}
          onChange={(e) => {
            const sync = e.target.checked;
            void go(
              'sync',
              () => api.restart({ sync }),
              sync ? 'Reopened with fsync on. Every write is durable before it returns.' : 'Reopened with fsync off. Fast, and no longer durable.',
              engine.resync,
            );
          }}
        />
        <span>
          fsync every write
          <small>{st?.sync === false ? 'Off: writes are fast and can be lost if the machine loses power.' : 'On: a write returns only once the disk has it.'}</small>
        </span>
      </label>

      <div className="btn-row">
        <button
          className={armed ? 'btn danger' : 'btn quiet'}
          disabled={off}
          onClick={() => {
            if (!armed) {
              setArmed(true);
              return;
            }
            setArmed(false);
            void go('reset', api.reset, 'Wiped the store. It is empty again.', () => {
              engine.scene.clear();
              engine.resync();
            });
          }}
        >
          {armed ? 'Click again to delete everything' : 'Wipe store'}
        </button>
      </div>

      {note && (
        <p className={note.tone === 'err' ? 'err' : 'ok'} role="status">
          {note.text}
        </p>
      )}
    </section>
  );
}
