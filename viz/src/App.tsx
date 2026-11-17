import { useState } from 'react';
import { useEngine } from './engine';
import { EventLog } from './EventLog';
import { int } from './format';
import { Metrics } from './Metrics';
import { Stage } from './Stage';
import { StoreControls } from './StoreControls';
import { TryIt } from './TryIt';
import { Workload } from './Workload';

export function App() {
  const engine = useEngine();
  const { state: st, link } = engine;
  const [startSignal, setStartSignal] = useState(0);
  const lost = (st?.eventsDropped ?? 0) + (st?.viewerDropped ?? 0);

  return (
    <div className="app">
      <header className="top">
        <div className="brand">
          <svg width="22" height="22" viewBox="0 0 32 32" aria-hidden="true">
            <rect x="7" y="7" width="18" height="3.4" rx="1.7" fill="#ff9f3d" />
            <rect x="6" y="14" width="20" height="3.4" rx="1.7" fill="#b2705a" />
            <rect x="5" y="21" width="22" height="3.4" rx="1.7" fill="#5674a0" />
          </svg>
          <h1>Anvil</h1>
          <span className="brand-sub">live engine view</span>
        </div>
        <div className="top-meta">
          {st && (
            <span className="path" title={st.dir}>
              {st.dir.length > 38 ? `…${st.dir.slice(-37)}` : st.dir}
            </span>
          )}
          {st && <span className={st.sync ? 'pill' : 'pill warn'}>{st.sync ? 'durable' : 'fsync off'}</span>}
          {lost > 0 && (
            <span
              className="pill warn"
              title="The event buffer filled, so the engine dropped these instead of making a write wait. The picture is corrected from the server when that happens."
            >
              {int(lost)} events dropped
            </span>
          )}
          <span className={`link ${link}`} role="status">
            <i />
            {link === 'live' ? 'live' : link === 'connecting' ? 'connecting' : 'engine unreachable'}
          </span>
        </div>
      </header>

      {link === 'down' && (
        <p className="banner" role="alert">
          The engine is not answering. Start it with <code>go run ./cmd/anvil-viz</code> and this page will reconnect by itself.
        </p>
      )}

      <main className="main">
        <div className="left">
          <Stage engine={engine} onStart={() => setStartSignal((n) => n + 1)} />
          <EventLog engine={engine} />
        </div>
        <aside className="side" aria-label="Controls and numbers">
          <Workload engine={engine} startSignal={startSignal} />
          <TryIt engine={engine} />
          <StoreControls engine={engine} />
          <Metrics engine={engine} />
        </aside>
      </main>
    </div>
  );
}
