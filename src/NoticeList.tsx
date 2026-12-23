import { useState } from 'react';
import { dateTimeOf, describeNotice, noticeState } from './format';
import { StatusIcon } from './StatusBadge';
import type { Device, Notice } from './types';

const PAGE = 5;

export function NoticeList({ notices, devices, cooldownMs }: { notices: Notice[]; devices: Device[]; cooldownMs: number }) {
  const [limit, setLimit] = useState(PAGE);
  const names = new Map(devices.map((d) => [d.id, d.name]));
  return (
    <section className="notices" aria-labelledby="notices-title">
      <div className="section-head">
        <h2 id="notices-title">通知</h2>
        <p className="muted">同じ機器・同じ種類の通知は{cooldownMs / 1000}秒以内に繰り返しません。すべての変化は下の履歴に残ります</p>
      </div>
      {notices.length === 0 ? (
        <p className="empty-history">通知はまだありません</p>
      ) : (
        <ol>
          {notices.slice(0, limit).map((n) => (
            <li key={n.id} data-notice={n.kind} data-notice-device={n.deviceId}>
              <StatusIcon state={noticeState[n.kind]} />
              <p><strong>{names.get(n.deviceId)}</strong> <span className="muted nowrap">{n.deviceId}</span><br />{describeNotice(n)}</p>
              <time className="num muted" dateTime={new Date(n.at).toISOString()}>{dateTimeOf(n.at)}</time>
            </li>
          ))}
        </ol>
      )}
      {notices.length > limit && (
        <button type="button" onClick={() => setLimit(limit + 20)}>さらに表示（残り{notices.length - limit}件）</button>
      )}
    </section>
  );
}
