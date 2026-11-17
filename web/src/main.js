import Lenis from 'lenis';
import 'lenis/dist/lenis.css'; // required by Lenis, not optional — see web/README.md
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
           the recovery path and nothing else. Testing durability means dropping the
           writes that were never fsynced, and a killed process cannot do that.`,
    stat: { value: '19,462', label: 'acked writes surviving with fsync switched off' },
  },
  {
    id: 'power',
    kicker: 'So the power was cut',
    title: 'Before every one of 412 disk operations, in turn.',
    body: `The engine does its file I/O through one small interface. In the power-loss
           suite that interface is a filesystem that remembers what was fsynced — file
           contents and directory entries separately — and throws the rest away. Power is
           cut before each filesystem operation of a workload in turn, then at random
           across 25,000 disks. No acknowledged write was lost. The fsync-off store that
           sailed through kill -9 loses data on the first cut, and four fsyncs deleted
           from the engine one at a time were each caught. It is a simulation at the
           filesystem layer, not a real power cut, and it says so.`,
    stat: { value: '100,000', label: 'simulated power losses, 13.7M acknowledged writes, none lost' },
  },
  {
    id: 'losses',
    kicker: 'Against SQLite and Pebble',
    title: 'It loses, and the losses are published.',
    body: `A million keys, eight workloads, three runs each. Pebble scans ranges 10.7 times
           faster, because Anvil does not compact yet and every scan has to merge thirty
           overlapping tables. Overwrite every key five times and Anvil takes 5.49 times the
           space of its live data, against Pebble's 1.57 — but writes each byte to disk 2.31
           times, against Pebble's 6.69. That is the LSM trade-off measured from both ends,
           and compaction is the knob between them. Random writes beat SQLite's B-tree by 16
           times. Durable writes tie at about 3 ms, all waiting on the same fsync.`,
    stat: { value: '5.49×', label: 'space amplification with no compaction, against Pebble’s 1.57×' },
  },
  {
    id: 'watch',
    kicker: 'The part you can see',
    title: 'One command, and the tree is on screen.',
    body: `<code>go run ./cmd/anvil-viz</code> opens a real store and draws it live: the
           log filling, keys landing in the memtable in sorted order, a flush falling into
           a new table, reads walking down the tables while Bloom filters turn them away.
           Sequential keys make a staircase; random ones overlap. The instrumentation is
           never in the write path — events go to a bounded buffer and are dropped, and
           counted, when it is full.`,
  },
];

const STATUS = [
  ['Tier 0', 'Append-only log, in-memory index, crash recovery', 'done'],
  ['Tier 1', 'WAL, skip-list memtable, SSTables, Bloom filters', 'done'],
  ['Tier 2', 'Range scans and the live visualizer are in. Compaction and the manifest are next.', 'next'],
  ['Tier 3', 'Benchmarked against SQLite and Pebble. Leveled vs tiered waits on compaction.', 'next'],
  ['Tier 4', 'Crash matrix in CI, simulated power loss', 'done'],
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
            <a class="btn" href="${REPO}/blob/main/results/power_loss.md">The power-loss results</a>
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
          <p class="body small">90 tests across eight packages, run under the race detector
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
  const lenis = reduced ? null : new Lenis({ duration: 1.1, smoothWheel: true });

  // Everything below reads these, so they are established before anything can
  // fire. An earlier version called apply() above this line, which reached
  // markActiveDot -> dots while dots was still in its temporal dead zone: the
  // ReferenceError aborted the rest of boot(), so the observer below never ran
  // and every chapter stayed at opacity 0.
  let offset = 0;
  const dots = [...document.querySelectorAll('.dot')];
  const targets = dots.map((d) => document.getElementById(d.dataset.target));

  function markActiveDot() {
    const mid = offset + window.innerHeight / 2;
    let active = 0;
    targets.forEach((el, i) => {
      if (el && el.offsetTop <= mid) active = i;
    });
    dots.forEach((d, i) => d.classList.toggle('on', i === active));
  }

  // Progress spans the entire scrollable range, not a fixed number of viewport
  // heights. Dividing by `innerHeight * 2` saturated at 1,642px on a page that
  // scrolls 4,659px, so the hero sat frozen for the last two thirds of it.
  const scrollRange = () =>
    Math.max(1, document.documentElement.scrollHeight - window.innerHeight);

  const apply = () => {
    hero.setProgress(offset / scrollRange());
    markActiveDot();
  };

  // One source of truth for the scroll position, sampled once a frame.
  //
  // It has to be Lenis's own value when Lenis is driving, not window.scrollY:
  // Lenis animates toward the target in its own loop, so the window value lags
  // it or — during a programmatic scrollTo — doesn't move at all, which leaves
  // the hero frozen while the page visibly scrolls.
  //
  // Sampling in the frame loop rather than in Lenis's `scroll` event is what
  // makes that reliable. The event only fires when Lenis itself changes the
  // position, so a scroll it didn't originate updated nothing.
  if (lenis) {
    const frame = (t) => {
      lenis.raf(t);
      if (lenis.scroll !== offset) {
        offset = lenis.scroll;
        apply();
      }
      requestAnimationFrame(frame);
    };
    requestAnimationFrame(frame);
  } else {
    window.addEventListener(
      'scroll',
      () => {
        offset = window.scrollY;
        apply();
      },
      { passive: true }
    );
  }
  window.addEventListener('resize', apply);

  dots.forEach((d, i) =>
    d.addEventListener('click', () => {
      const el = targets[i];
      if (!el) return;
      if (lenis) lenis.scrollTo(el);
      else el.scrollIntoView({ behavior: 'smooth' });
    })
  );

  // Reveal chapters as they arrive. The hidden state is keyed off this class,
  // so the copy is only ever hidden once something is actually able to show it
  // again — a JS failure leaves the page readable rather than blank.
  document.documentElement.classList.add('js-reveal');
  const io = new IntersectionObserver(
    (entries) => entries.forEach((e) => e.target.classList.toggle('in', e.isIntersecting)),
    { threshold: 0.25 }
  );
  document.querySelectorAll('.chapter').forEach((c) => io.observe(c));

  apply();
}

boot();
