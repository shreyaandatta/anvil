import Lenis from 'lenis';
import { Hero } from './hero.js';
import './style.css';

const REPO = 'https://github.com/shreyaandatta/anvil';

const CHAPTERS = [
  {
    id: 'contract',
    kicker: 'The contract',
    title: 'A write that returns nil has been fsynced.',
    body: `Stated first, in the package doc, because a contract you haven't written
           down can't be violated — or verified. Everything else about this store is
           negotiable. That sentence is the thing the test suite exists to attack.`,
    stat: { value: '2.82 ms', label: 'cost of one durable write on macOS (F_FULLFSYNC)' },
  },
  {
    id: 'shape',
    kicker: 'The shape',
    title: 'A log, a sorted buffer, and immutable files.',
    body: `Writes land in a write-ahead log, then a skip-list memtable. At the size
           threshold the memtable is written out in key order as an SSTable — immutable,
           with its own Bloom filter — and the log is truncated. Reads walk the memtable,
           then each table newest to oldest, and stop at the first one that knows the key.`,
    stat: { value: '110 ns', label: 'to reject an absent key, vs 2,108 ns for a hit — 19x' },
  },
  {
    id: 'ordering',
    kicker: 'The ordering',
    title: 'Durable first, then truncate. Never the reverse.',
    body: `A flush must make the SSTable durable before the log is truncated. The other
           order loses everything the log was holding if you die in between. This order can
           leave the same data in both places, which is harmless — replay puts it back in
           the memtable, and the memtable wins. A recoverable duplicate beats an
           unrecoverable gap, every time.`,
  },
  {
    id: 'bug',
    kicker: 'The bug',
    title: 'One badly timed crash used to brick the whole store.',
    body: `Killed partway through writing a table, Anvil left a partial .sst on disk —
           then tried to open it on every subsequent start and refused to come up at all.
           Tables are now built under a temp name and renamed into place, so a .sst either
           exists complete or doesn't exist. The harness found it. A passing suite hadn't:
           the first run reported zero SSTables, because the default memtable meant no
           flush ever happened.`,
    stat: { value: '536', label: 'SSTables written and reopened across 40 hard kills' },
  },
  {
    id: 'honest',
    kicker: 'The part nobody says',
    title: 'kill -9 does not test durability.',
    body: `SIGKILL kills the process, not the machine. The page cache survives it, so
           every buffered write still lands. Anvil passes its crash suite with fsync
           disabled entirely — 19,462 acknowledged writes, none lost. That result measures
           the recovery path and nothing else. Real power-loss testing means dropping
           un-fsynced writes at the fault point, which isn't built yet, so no power-loss
           claim is made.`,
    stat: { value: '19,462', label: 'acked writes surviving with fsync switched off' },
  },
];

const STATUS = [
  ['Tier 0', 'Append-only log, in-memory index, crash recovery', 'done'],
  ['Tier 1', 'WAL, skip-list memtable, SSTables, Bloom filters', 'done'],
  ['Tier 2', 'Compaction, manifest, range iterators', 'next'],
  ['Tier 3', 'Leveled vs tiered, benchmarks against SQLite and Pebble', ''],
  ['Tier 4', 'Crash matrix in CI, power-loss fault injection', ''],
  ['Tier 5', 'Concurrency, group commit, snapshot reads', ''],
];

function chapterHTML(c) {
  const stat = c.stat
    ? `<div class="stat"><span class="stat-v">${c.stat.value}</span>
       <span class="stat-l">${c.stat.label}</span></div>`
    : '';
  return `
    <section class="chapter" id="${c.id}">
      <div class="chapter-inner">
        <p class="kicker">${c.kicker}</p>
        <h2>${c.title}</h2>
        <p class="body">${c.body}</p>
        ${stat}
      </div>
    </section>`;
}

function render() {
  const app = document.getElementById('app');
  app.innerHTML = `
    <div class="hero-mount" aria-hidden="true"></div>

    <div class="dots" role="navigation" aria-label="Sections">
      ${['top', ...CHAPTERS.map((c) => c.id), 'status']
        .map((id) => `<button class="dot" data-target="${id}" aria-label="${id}"></button>`)
        .join('')}
    </div>

    <main>
      <section class="hero" id="top">
        <div class="hero-copy">
          <h1>Anvil</h1>
          <p class="tagline">An embedded key-value store, written from scratch in Go,
            built to be hammered and not break.</p>
          <p class="sub">Write-ahead log · skip-list memtable · immutable SSTables ·
            Bloom filters · crash recovery that has been tested by actually crashing it.</p>
          <div class="cta">
            <a class="btn primary" href="${REPO}">Read the code</a>
            <a class="btn" href="${REPO}/blob/main/results/crash_kill9.md">The crash results</a>
          </div>
        </div>
        <p class="scroll-hint">scroll</p>
      </section>

      ${CHAPTERS.map(chapterHTML).join('')}

      <section class="chapter" id="status">
        <div class="chapter-inner">
          <p class="kicker">Where it is</p>
          <h2>Built in tiers, and only the finished ones are claimed.</h2>
          <ul class="tiers">
            ${STATUS.map(
              ([t, d, s]) => `
              <li class="${s}">
                <span class="tier-n">${t}</span>
                <span class="tier-d">${d}</span>
                <span class="tier-s">${s || ''}</span>
              </li>`
            ).join('')}
          </ul>
          <p class="body small">51 tests across five packages, run under the race detector
            on Linux and macOS. No experimental number on this page was estimated — each one
            is in <a href="${REPO}/tree/main/results">results/</a> with the command that
            produced it.</p>
          <div class="cta">
            <a class="btn primary" href="${REPO}">github.com/shreyaandatta/anvil</a>
          </div>
        </div>
      </section>

      <footer>
        <span>Built by <a href="https://github.com/shreyaandatta">Shreyaan Datta</a></span>
        <span>CSE undergraduate, Manipal University Jaipur</span>
      </footer>
    </main>`;
}

function boot() {
  render();

  const hero = new Hero(document.querySelector('.hero-mount'));
  if (import.meta.env.DEV) window.__hero = hero;

  const reduced = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  let lenis = null;
  if (!reduced) {
    lenis = new Lenis({ duration: 1.1, smoothWheel: true });
    const raf = (t) => {
      lenis.raf(t);
      requestAnimationFrame(raf);
    };
    requestAnimationFrame(raf);
  }

  // The hero forms over the first two viewport heights, then holds.
  //
  // The scroll offset has to come from Lenis when Lenis is driving, not from
  // window.scrollY: it runs its own animation loop and the window value lags
  // behind — or stays put entirely — so reading it leaves the hero frozen at
  // zero while the page visibly moves.
  let scrollY = 0;
  const apply = () => {
    hero.setProgress(scrollY / (window.innerHeight * 2));
    markActiveDot();
  };
  if (lenis) {
    lenis.on('scroll', (e) => {
      scrollY = e.scroll ?? window.scrollY;
      apply();
    });
  }
  window.addEventListener(
    'scroll',
    () => {
      if (!lenis) scrollY = window.scrollY;
      apply();
    },
    { passive: true }
  );
  apply();

  const dots = [...document.querySelectorAll('.dot')];
  dots.forEach((d) =>
    d.addEventListener('click', () => {
      const el = document.getElementById(d.dataset.target);
      if (!el) return;
      if (lenis) lenis.scrollTo(el);
      else el.scrollIntoView({ behavior: 'smooth' });
    })
  );

  function markActiveDot() {
    const mid = scrollY + window.innerHeight / 2;
    let active = 0;
    dots.forEach((d, i) => {
      const el = document.getElementById(d.dataset.target);
      if (el && el.offsetTop <= mid) active = i;
    });
    dots.forEach((d, i) => d.classList.toggle('on', i === active));
  }

  // Reveal chapters as they arrive.
  const io = new IntersectionObserver(
    (entries) => entries.forEach((e) => e.target.classList.toggle('in', e.isIntersecting)),
    { threshold: 0.25 }
  );
  document.querySelectorAll('.chapter').forEach((c) => io.observe(c));
}

boot();
