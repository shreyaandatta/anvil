export function bytes(n: number): string {
  if (!Number.isFinite(n)) return '–';
  if (n < 1024) return `${Math.round(n)} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(n < 10 * 1024 ? 1 : 0)} KB`;
  if (n < 1024 ** 3) return `${(n / 1024 ** 2).toFixed(n < 10 * 1024 ** 2 ? 1 : 0)} MB`;
  return `${(n / 1024 ** 3).toFixed(1)} GB`;
}

const intFmt = new Intl.NumberFormat('en-US');

export function int(n: number): string {
  return intFmt.format(Math.round(n));
}

export function rate(n: number): string {
  if (n >= 100) return int(n);
  if (n >= 10) return n.toFixed(0);
  if (n > 0) return n.toFixed(1);
  return '0';
}

export function ratio(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return '–';
  return `${n.toFixed(n < 10 ? 2 : 1)}×`;
}

export function percent(n: number): string {
  if (!Number.isFinite(n)) return '–';
  return `${(n * 100).toFixed(n > 0.995 || n < 0.005 ? 1 : 0)}%`;
}

export function micros(us: number): string {
  if (us < 1000) return `${us} µs`;
  if (us < 1_000_000) return `${(us / 1000).toFixed(us < 10_000 ? 2 : 1)} ms`;
  return `${(us / 1_000_000).toFixed(2)} s`;
}

export function clock(d: Date): string {
  return d.toLocaleTimeString('en-GB', { hour12: false });
}

export function tableLabel(name: string): string {
  return name.replace(/\.sst$/, '');
}
