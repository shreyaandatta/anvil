import { useEffect, useState } from 'react';
import type { Engine } from './engine';
import { clock } from './format';

export function EventLog({ engine }: { engine: Engine }) {
  const { scene } = engine;
  const [, setVersion] = useState(0);

  // The log is appended to from the event stream; look for news a few times a
  // second rather than re-rendering on every event.
  useEffect(() => {
    let seen = scene.logVersion;
    const t = window.setInterval(() => {
      if (scene.logVersion !== seen) {
        seen = scene.logVersion;
        setVersion(seen);
      }
    }, 250);
    return () => window.clearInterval(t);
  }, [scene]);

  const entries = scene.log.slice(0, 30);
  return (
    <section className="log" aria-labelledby="log-h">
      <h2 id="log-h">What just happened</h2>
      {entries.length === 0 ? (
        <p className="hint">Flushes, recoveries and compactions are written up here as they happen.</p>
      ) : (
        <ol aria-live="polite">
          {entries.map((e) => (
            <li key={e.id} className={`log-${e.tone}`}>
              <time>{clock(e.at)}</time>
              <span>{e.text}</span>
            </li>
          ))}
        </ol>
      )}
    </section>
  );
}
