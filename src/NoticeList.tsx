import { useState } from 'react';
import { post } from './api';
import { dateTimeOf, describeNotice, noticeState } from './format';
import { StatusIcon } from './StatusBadge';
import type { Device, Notice } from './types';

const PAGE = 5;

interface Props {
  notices: Notice[];
  devices: Device[];
  cooldownMs: number;
  readThrough: number;
  live: boolean;
}

export function NoticeList({ notices, devices, cooldownMs, readThrough, live }: Props) {
  const [limit, setLimit] = useState(PAGE);
  const [error, setError] = useState<string | null>(null);
  const names = new Map(devices.map((d) => [d.id, d.name]));
  const newest = notices[0]?.id ?? 0;
  const unread = notices.filter((n) => n.id > readThrough).length;
  // 表示している通知までを既読にする。操作の直前に届いた通知は未読のまま残る
  const markRead = async () => setError(await post('/api/notices/read', { through: newest }));
  return (
    <section className="notices" aria-labelledby="notices-title">
      <div className="section-head">
        <h2 id="notices-title">通知{unread > 0 && <span className="unread-count">未読 {unread}件</span>}</h2>
        <p className="muted">同じ機器・同じ種類の通知は{cooldownMs / 1000}秒以内に繰り返しません。すべての変化は下の履歴に残ります</p>
      </div>
      {unread > 0 && <button type="button" className="mark-read" disabled={!live} onClick={() => void markRead()}>すべて既読にする</button>}
      {error && <p className="error" role="alert">{error}</p>}
      {notices.length === 0 ? (
        <p className="empty-history">通知はまだありません</p>
      ) : (
        <ol>
          {notices.slice(0, limit).map((n) => (
            <li key={n.id} data-notice={n.kind} data-notice-device={n.deviceId} data-unread={n.id > readThrough}>
              <StatusIcon state={noticeState[n.kind]} />
              <p><strong>{names.get(n.deviceId)}</strong> <span className="muted nowrap">{n.deviceId}</span>{n.id > readThrough && <span className="unread">未読</span>}<br />{describeNotice(n)}</p>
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
