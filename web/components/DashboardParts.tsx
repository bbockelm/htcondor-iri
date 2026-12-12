'use client';

import { useState } from 'react';

import s from './dashboard.module.css';

// Pieces the home and admin dashboards share: number tiles, the
// 24 hours / 7 days switch, and a small stacked bar chart in SVG.

export const chartColors = { main: '#1f5fae', bad: '#b3261e' };

export type Window = '24h' | '7d';

export function WindowToggle({ value, onChange }: { value: Window; onChange: (w: Window) => void }) {
  return (
    <span className={s.toggle} role="group" aria-label="Period">
      {(['24h', '7d'] as const).map((w) => (
        <button key={w} type="button" aria-pressed={value === w} data-window={w} onClick={() => onChange(w)}>
          {w === '24h' ? '24 hours' : '7 days'}
        </button>
      ))}
    </span>
  );
}

export function Tile({ id, label, value, sub, bad }: { id: string; label: string; value: string; sub?: string; bad?: boolean }) {
  return (
    <div className={bad ? `${s.tile} ${s.tileBad}` : s.tile} data-tile={id}>
      <div className={s.label}>{label}</div>
      <div className={s.value} data-value>
        {value}
      </div>
      {sub && <div className={s.sub}>{sub}</div>}
    </div>
  );
}

export function Tiles({ children }: { children: React.ReactNode }) {
  return <div className={s.tiles}>{children}</div>;
}

export function Head({ title, note, children }: { title: string; note?: string; children?: React.ReactNode }) {
  return (
    <div className={s.head}>
      <h2>{title}</h2>
      {children}
      {note && <span className={s.note}>{note}</span>}
    </div>
  );
}

const nf = new Intl.NumberFormat();

export function fmtCount(n: number): string {
  return nf.format(Math.round(n));
}

export function fmtHours(h: number): string {
  if (h === 0) return '0';
  if (h < 10) return h.toFixed(1);
  return nf.format(Math.round(h));
}

export function fmtBytes(b: number): string {
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
  let i = 0;
  while (b >= 1024 && i < units.length - 1) {
    b /= 1024;
    i++;
  }
  return (i === 0 || b >= 100 ? Math.round(b).toString() : b.toFixed(1)) + ' ' + units[i];
}

export function fmtPercent(p: number): string {
  return (p < 10 ? p.toFixed(1) : Math.round(p).toString()) + '%';
}

export interface Series {
  name: string;
  color: string;
  values: number[];
}

/**
 * A stacked bar chart: one bar per slot, the series stacked from the
 * baseline in order. Hovering a slot shows its time and values.
 */
export function BarChart({
  id,
  title,
  times,
  span,
  series,
  format = fmtCount,
}: {
  id: string;
  title: string;
  /** Each slot's start, in Unix seconds. */
  times: number[];
  /** A slot's length in seconds. */
  span: number;
  series: Series[];
  /** Formats a value for the tooltip and the axis. */
  format?: (n: number) => string;
}) {
  const [hover, setHover] = useState<number | null>(null);
  const n = times.length;
  const totals = times.map((_, i) => series.reduce((a, se) => a + (se.values[i] ?? 0), 0));
  const peak = Math.max(0, ...totals);
  const max = peak > 0 ? peak : 1;
  const W = 600;
  const H = 100;
  const step = W / Math.max(n, 1);
  const gap = step > 6 ? 2 : step > 3 ? 1 : 0;
  const bw = Math.max(step - gap, 0.5);
  const label = (t: number) => {
    const d = new Date(t * 1000);
    return span >= 86400
      ? d.toLocaleDateString(undefined, { month: 'short', day: 'numeric' })
      : d.toLocaleString(undefined, { weekday: 'short', hour: 'numeric' });
  };
  const summary = series.map((se) => `${se.name} ${format(se.values.reduce((a, b) => a + b, 0))}`).join(', ');
  return (
    <div className={s.chart} id={id} data-chart={id}>
      <div className={s.chartTitle}>
        <span>{title}</span>
        {series.length > 1 && (
          <span className={s.legend}>
            {series.map((se) => (
              <span key={se.name}>
                <span className={s.swatch} style={{ background: se.color }} />
                {se.name}
              </span>
            ))}
          </span>
        )}
      </div>
      <svg
        viewBox={`0 0 ${W} ${H}`}
        preserveAspectRatio="none"
        role="img"
        aria-label={`${title}: ${summary}`}
        onMouseLeave={() => setHover(null)}
      >
        <line x1={0} x2={W} y1={H} y2={H} stroke="var(--line)" strokeWidth={1} vectorEffect="non-scaling-stroke" />
        {times.map((t, i) => {
          let y = H;
          const x = i * step + gap / 2;
          return (
            <g key={t} opacity={hover === null || hover === i ? 1 : 0.55}>
              {series.map((se) => {
                const v = se.values[i] ?? 0;
                if (v <= 0) return null;
                const h = Math.max((v / max) * (H - 4), 1);
                y -= h;
                return <rect key={se.name} x={x} y={y} width={bw} height={h} fill={se.color} />;
              })}
              <rect
                x={i * step}
                y={0}
                width={step}
                height={H}
                fill="transparent"
                onMouseEnter={() => setHover(i)}
                data-slot={i}
              />
            </g>
          );
        })}
      </svg>
      <div className={s.axis}>
        <span>{n > 0 ? label(times[0]) : ''}</span>
        <span>peak {format(peak)}</span>
        <span>now</span>
      </div>
      {hover !== null && (
        <div className={s.tip} style={{ left: `clamp(6rem, ${((hover + 0.5) / n) * 100}%, calc(100% - 6rem))` }} role="tooltip">
          {label(times[hover])}
          {series.map((se) => (
            <span key={se.name}>
              {' · '}
              {se.name} {format(se.values[hover] ?? 0)}
            </span>
          ))}
        </div>
      )}
    </div>
  );
}

export function Charts({ children }: { children: React.ReactNode }) {
  return <div className={s.charts}>{children}</div>;
}

export const styles = s;
