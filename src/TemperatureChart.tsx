import { useState, type KeyboardEvent, type PointerEvent } from 'react';
import { timeOf } from './format';
import type { Reading } from './types';

const W = 320;
const H = 108;
const LEFT = 30;
const RIGHT = 10;
const TOP = 8;
const BOTTOM = 20;
const WINDOW_MS = 180_000;
const Y_TICKS = [20, 60, 100];

interface Props {
  name: string;
  history: Reading[];
  now: number;
  warningTemp: number;
  gapMs: number;
}

/** 直近3分の温度。受信が途切れた区間は線を結ばず、空白のまま表示する。 */
export function TemperatureChart({ name, history, now, warningTemp, gapMs }: Props) {
  const [activeAt, setActiveAt] = useState<number | null>(null);
  const points = history.filter((r) => r.at >= now - WINDOW_MS && r.at <= now);
  const temps = points.map((p) => p.temperature);
  const lo = Math.min(20, ...temps);
  const hi = Math.max(100, ...temps);
  const x = (at: number) => LEFT + ((at - now + WINDOW_MS) / WINDOW_MS) * (W - LEFT - RIGHT);
  const y = (t: number) => TOP + ((hi - t) / (hi - lo)) * (H - TOP - BOTTOM);

  const path = points
    .map((p, i) => {
      const joined = i > 0 && p.at - points[i - 1].at < gapMs;
      return `${joined ? 'L' : 'M'}${x(p.at).toFixed(1)} ${y(p.temperature).toFixed(1)}`;
    })
    .join('');
  const last = points.at(-1);
  const active = points.find((p) => p.at === activeAt);

  const onMove = (e: PointerEvent<SVGSVGElement>) => {
    const box = e.currentTarget.getBoundingClientRect();
    const px = ((e.clientX - box.left) / box.width) * W;
    let best: Reading | undefined;
    for (const p of points) {
      if (!best || Math.abs(x(p.at) - px) < Math.abs(x(best.at) - px)) best = p;
    }
    setActiveAt(best?.at ?? null);
  };
  const onKey = (e: KeyboardEvent) => {
    if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
    e.preventDefault();
    const i = points.findIndex((p) => p.at === activeAt);
    const next = i < 0 ? points.length - 1 : i + (e.key === 'ArrowLeft' ? -1 : 1);
    setActiveAt(points[Math.min(points.length - 1, Math.max(0, next))]?.at ?? null);
  };

  return (
    <div className="chart">
      <svg
        viewBox={`0 0 ${W} ${H}`}
        role="img"
        tabIndex={0}
        aria-label={
          last
            ? `${name}の直近3分の温度グラフ。最新 ${last.temperature.toFixed(1)}℃。左右の矢印キーで値を確認できます`
            : `${name}の直近3分の温度グラフ。データなし`
        }
        onPointerMove={onMove}
        onPointerLeave={() => setActiveAt(null)}
        onFocus={() => setActiveAt(last?.at ?? null)}
        onBlur={() => setActiveAt(null)}
        onKeyDown={onKey}
      >
        {Y_TICKS.map((t) => (
          <g key={t}>
            <line className="grid" x1={LEFT} x2={W - RIGHT} y1={y(t)} y2={y(t)} />
            <text className="tick" x={LEFT - 6} y={y(t) + 3} textAnchor="end">{t}</text>
          </g>
        ))}
        <text className="tick" x={LEFT} y={H - 4}>3分前</text>
        <text className="tick" x={W - RIGHT} y={H - 4} textAnchor="end">現在</text>
        <line className="limit" x1={LEFT} x2={W - RIGHT} y1={y(warningTemp)} y2={y(warningTemp)} />
        <text className="tick" x={LEFT + 4} y={y(warningTemp) - 4}>警告 {warningTemp}℃</text>
        <path className="line" d={path} />
        {last && <circle className="dot" cx={x(last.at)} cy={y(last.temperature)} r={4} />}
        {active && (
          <>
            <line className="crosshair" x1={x(active.at)} x2={x(active.at)} y1={TOP} y2={H - BOTTOM} />
            <circle className="dot" cx={x(active.at)} cy={y(active.temperature)} r={4} />
          </>
        )}
        {points.length === 0 && (
          <text className="empty" x={(LEFT + W) / 2} y={H / 2 + 14} textAnchor="middle">直近3分のデータはありません</text>
        )}
      </svg>
      {active && (
        <div className="tooltip" role="status" style={{ left: `${Math.min(80, Math.max(20, (x(active.at) / W) * 100))}%` }}>
          <strong>{active.temperature.toFixed(1)}℃</strong> {timeOf(active.at)}
        </div>
      )}
    </div>
  );
}
