import { useState } from 'react';
import { api } from './api';
import type { Engine } from './engine';
import { micros, tableLabel } from './format';
import type { ReadTrace } from './scene';

type Result =
  | { kind: 'put'; key: string; micros: number }
  | { kind: 'del'; key: string; micros: number }
  | { kind: 'get'; key: string; found: boolean; value?: string; micros: number; trace: ReadTrace | null }
  | { kind: 'scan'; start: string; pairs: { key: string; value: string }[]; more: boolean; micros: number }
  | { kind: 'error'; message: string };

function where(t: ReadTrace): string {
  const parts: string[] = [];
  if (t.end === 'memtable') parts.push(t.tombstone ? 'A tombstone in the memtable ended the search.' : 'Answered by the memtable, before any table was looked at.');
  else if (t.end === 'miss') parts.push('No table had it.');
  else parts.push(t.tombstone ? `A tombstone in ${tableLabel(t.end)} ended the search.` : `Answered by table ${tableLabel(t.end)}.`);
  if (t.rejects > 0) parts.push(`${t.rejects} ${t.rejects === 1 ? 'filter' : 'filters'} said no without a disk read.`);
  if (t.falsePositives > 0) parts.push(`${t.falsePositives} said maybe and ${t.falsePositives === 1 ? 'was' : 'were'} wrong.`);
  return parts.join(' ');
}

export function TryIt({ engine }: { engine: Engine }) {
  const [key, setKey] = useState('');
  const [value, setValue] = useState('');
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<Result | null>(null);
  const k = key.trim();

  const act = async (kind: 'put' | 'get' | 'del' | 'scan') => {
    if (busy) return;
    if (!k && kind !== 'scan') {
      setResult({ kind: 'error', message: 'Type a key first.' });
      return;
    }
    setBusy(true);
    try {
      if (kind === 'put') {
        const r = await engine.run(() => api.put(k, value));
        setResult(r.ok ? { kind: 'put', key: k, micros: r.value.micros } : { kind: 'error', message: r.error.message });
      } else if (kind === 'del') {
        const r = await engine.run(() => api.del(k));
        setResult(r.ok ? { kind: 'del', key: k, micros: r.value.micros } : { kind: 'error', message: r.error.message });
      } else if (kind === 'get') {
        const tracing = engine.scene.waitForTrace(k);
        const r = await engine.run(() => api.get(k));
        if (!r.ok) setResult({ kind: 'error', message: r.error.message });
        else setResult({ kind: 'get', key: k, ...r.value, trace: await tracing });
      } else {
        const r = await engine.run(() => api.scan(k, 8));
        setResult(r.ok ? { kind: 'scan', start: k, ...r.value } : { kind: 'error', message: r.error.message });
      }
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="panel" aria-labelledby="try-h">
      <div className="panel-head">
        <h2 id="try-h">Try a key</h2>
      </div>
      <form
        className="try"
        onSubmit={(e) => {
          e.preventDefault();
          void act(value ? 'put' : 'get');
        }}
      >
        <label className="field">
          <span className="field-label">Key</span>
          <input value={key} onChange={(e) => setKey(e.target.value)} placeholder="k000042" spellCheck={false} autoComplete="off" />
        </label>
        <label className="field">
          <span className="field-label">Value</span>
          <input value={value} onChange={(e) => setValue(e.target.value)} placeholder="only needed for Put" spellCheck={false} autoComplete="off" />
        </label>
        <div className="btn-row">
          <button type="button" className="btn" disabled={busy} onClick={() => void act('put')}>
            Put
          </button>
          <button type="button" className="btn" disabled={busy} onClick={() => void act('get')}>
            Get
          </button>
          <button type="button" className="btn" disabled={busy} onClick={() => void act('del')}>
            Delete
          </button>
          <button type="button" className="btn" disabled={busy} onClick={() => void act('scan')} title="List the next 8 keys in order, starting at this key">
            Scan
          </button>
        </div>
        <button type="submit" hidden />
      </form>

      <div className="result" role="status" aria-live="polite">
        {!result && <p className="hint">Get a key to see which table answers it and how many filters let the read skip a table.</p>}
        {result?.kind === 'error' && <p className="err">{result.message}</p>}
        {result?.kind === 'put' && (
          <p>
            Wrote <code>{result.key}</code> to the log, then the memtable, in {micros(result.micros)}.
          </p>
        )}
        {result?.kind === 'del' && (
          <p>
            Wrote a tombstone for <code>{result.key}</code> in {micros(result.micros)}. Nothing was erased; the tombstone hides any older copy.
          </p>
        )}
        {result?.kind === 'get' && (
          <>
            <p>
              <code>{result.key}</code>{' '}
              {result.found ? (
                <>
                  = <code className="val">{result.value}</code>
                </>
              ) : (
                <span className="absent">is not in the store</span>
              )}{' '}
              <span className="took">{micros(result.micros)}</span>
            </p>
            {result.trace && <p className="trace">{where(result.trace)}</p>}
          </>
        )}
        {result?.kind === 'scan' &&
          (result.pairs.length === 0 ? (
            <p className="absent">No keys at or after {result.start ? <code>{result.start}</code> : 'the start'}.</p>
          ) : (
            <>
              <ol className="scan">
                {result.pairs.map((p) => (
                  <li key={p.key}>
                    <code>{p.key}</code>
                    <span className="val">{p.value}</span>
                  </li>
                ))}
              </ol>
              <p className="trace">
                {result.more ? 'The first 8 keys in order, ' : 'Every key in order, '}merged from the memtable and every table in {micros(result.micros)}.
              </p>
            </>
          ))}
      </div>
    </section>
  );
}
