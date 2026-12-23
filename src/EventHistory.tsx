import { useState } from 'react';
import { dateTimeOf, describeEvent } from './format';
import { StatusBadge } from './StatusBadge';
import type { Device, MonitorEvent } from './types';

const PAGE = 20;

export function EventHistory({ events, devices }: { events: MonitorEvent[]; devices: Device[] }) {
  const [deviceId, setDeviceId] = useState('');
  const [limit, setLimit] = useState(PAGE);
  const names = new Map(devices.map((d) => [d.id, d.name]));
  const filtered = deviceId ? events.filter((e) => e.deviceId === deviceId) : events;

  return (
    <section className="history" aria-labelledby="history-title">
      <div className="section-head">
        <h2 id="history-title">障害・復旧の履歴</h2>
        <label className="filter">
          機器
          <select value={deviceId} onChange={(e) => { setDeviceId(e.target.value); setLimit(PAGE); }}>
            <option value="">すべて</option>
            {devices.map((d) => <option key={d.id} value={d.id}>{d.id} {d.name}</option>)}
          </select>
        </label>
      </div>
      {filtered.length === 0 ? (
        <p className="empty-history">履歴はまだありません</p>
      ) : (
        <div className="table-wrap" tabIndex={0} role="region" aria-labelledby="history-title">
          <table>
            <thead>
              <tr><th scope="col">発生日時</th><th scope="col">機器</th><th scope="col">状態</th><th scope="col">内容</th></tr>
            </thead>
            <tbody>
              {filtered.slice(0, limit).map((e) => (
                <tr key={e.id} data-event={e.kind}>
                  <td className="num">{dateTimeOf(e.at)}</td>
                  <td>{names.get(e.deviceId)} <span className="muted nowrap">{e.deviceId}</span></td>
                  <td><StatusBadge state={e.to} /></td>
                  <td>{describeEvent(e)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {filtered.length > limit && (
        <button type="button" onClick={() => setLimit(limit + PAGE)}>さらに表示（残り{filtered.length - limit}件）</button>
      )}
    </section>
  );
}
