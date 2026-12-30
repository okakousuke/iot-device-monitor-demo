import { useState } from 'react';
import { post } from './api';
import { durationOf, timeOf } from './format';
import { StatusBadge } from './StatusBadge';
import { TemperatureChart } from './TemperatureChart';
import type { Device, Mode, Snapshot } from './types';

const modes: { value: Mode; label: string }[] = [
  { value: 'normal', label: '通常運転' },
  { value: 'hot', label: '高温' },
  { value: 'down', label: '通信断' },
];

interface Props {
  device: Device;
  now: number;
  limits: Snapshot['limits'];
  recovered: boolean;
  live: boolean;
  canOperate: boolean;
  external: boolean; // 架空クライアントが送信している
}

export function DeviceCard({ device: d, now, limits, recovered, live, canOperate, external }: Props) {
  const [pending, setPending] = useState<Mode | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [open, setOpen] = useState(false);
  const latest = d.history.at(-1);
  const stale = d.state === 'missing' || d.state === 'offline';

  const select = async (mode: Mode) => {
    if (pending) return; // 送信中の操作は受け付けず、要求の順序が入れ替わらないようにする
    setPending(mode);
    setError(await post('/api/simulator', { deviceId: d.id, mode }));
    setPending(null);
  };

  return (
    <article className={`card ${d.state}`} data-device={d.id} data-state={d.state} aria-labelledby={`${d.id}-name`}>
      <header>
        <div>
          <h3 id={`${d.id}-name`}>{d.name}</h3>
          <p className="muted">{d.id}・{d.location}</p>
        </div>
        <div className="badges">
          {recovered && <span className="recovered">復旧しました</span>}
          <StatusBadge state={d.state} />
        </div>
      </header>

      <div className="reading">
        <p className={stale ? 'temp stale' : 'temp'}>
          {latest ? latest.temperature.toFixed(1) : '--'}<span>℃</span>
        </p>
        <dl>
          <div>
            <dt>最終受信</dt>
            <dd title={d.lastSeen ? timeOf(d.lastSeen) : undefined}>
              {d.lastSeen ? `${durationOf(now - d.lastSeen)}前` : '初回待ち'}
            </dd>
          </div>
          <div>
            <dt>{d.faultSince ? '異常の継続' : '状態の継続'}</dt>
            <dd>{d.stateSince ? durationOf(now - (d.faultSince || d.stateSince)) : '--'}</dd>
          </div>
        </dl>
      </div>
      <p className="note">
        {latest ? `温度は ${timeOf(latest.at)} の値です` : '温度をまだ受信していません'}
      </p>

      <TemperatureChart
        name={d.name}
        history={d.history}
        now={now}
        warningTemp={d.warningTemp ?? limits.warningTemp}
        gapMs={limits.missingAfterMs}
      />

      <details onToggle={(e) => setOpen(e.currentTarget.open)}>
        <summary>測定値の一覧（{d.history.length}件）</summary>
        {open && (
          <div className="values" tabIndex={0} role="region" aria-label={`${d.name}の測定値`}>
            <table>
              <thead><tr><th scope="col">測定時刻</th><th scope="col">温度</th></tr></thead>
              <tbody>
                {[...d.history].reverse().map((r, i) => (
                  <tr key={`${r.at}-${d.history.length - i}`}><td>{timeOf(r.at)}</td><td>{r.temperature.toFixed(1)}℃</td></tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </details>

      {external ? <p className="note">送信元：架空クライアント（シミュレーターは停止中）</p> : <fieldset disabled={!live || !canOperate} aria-busy={pending !== null}>
        <legend>シミュレーターの動作{!canOperate && '（変更は管理者のみ）'}</legend>
        <div className="segmented">
          {modes.map((m) => (
            <label key={m.value}>
              <input
                type="radio"
                name={`mode-${d.id}`}
                value={m.value}
                checked={(pending ?? d.mode) === m.value}
                onChange={() => void select(m.value)}
              />
              <span>{m.label}</span>
            </label>
          ))}
        </div>
      </fieldset>}
      {error && <p className="error" role="alert">{error}</p>}
    </article>
  );
}
