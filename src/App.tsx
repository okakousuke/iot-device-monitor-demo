import { useCallback, useEffect, useRef, useState } from 'react';
import { fetchUser, post } from './api';
import { AdminPanel } from './AdminPanel';
import { DeviceCard } from './DeviceCard';
import { EventHistory } from './EventHistory';
import { describeNotice, noticeState, roleLabel, timeOf } from './format';
import { Login } from './Login';
import { NoticeList } from './NoticeList';
import { PasswordForm } from './PasswordForm';
import { StatusIcon } from './StatusBadge';
import type { Notice, Snapshot, State, User } from './types';
import { useMonitorStream, type Connection } from './useMonitorStream';

const tiles: { key: State; label: string; states: State[] }[] = [
  { key: 'normal', label: '正常', states: ['normal'] },
  { key: 'warning', label: '警告', states: ['warning'] },
  { key: 'missing', label: '未受信', states: ['waiting', 'missing'] },
  { key: 'offline', label: 'オフライン', states: ['offline'] },
];
const RECOVERED_MS = 10_000;
const TOAST_MS = 6_000;

const connectionLabel: Record<Connection, string> = {
  connecting: '接続中…',
  live: 'リアルタイム更新中',
  lost: '切断・再接続中',
};

/** 直前の受信以降に増えた通知を、一定時間だけ返す。 */
function useToasts(snapshot: Snapshot | null) {
  const lastId = useRef<number | null>(null);
  const [toasts, setToasts] = useState<Notice[]>([]);
  useEffect(() => {
    if (!snapshot) return;
    const newest = snapshot.notices[0]?.id ?? 0;
    const seen = lastId.current;
    lastId.current = newest;
    if (seen === null || newest <= seen) return;
    const added = snapshot.notices.filter((n) => n.id > seen);
    setToasts((t) => [...added, ...t].slice(0, 3));
    const ids = new Set(added.map((n) => n.id));
    window.setTimeout(() => setToasts((t) => t.filter((n) => !ids.has(n.id))), TOAST_MS);
  }, [snapshot]);
  return toasts;
}

export function App() {
  const [user, setUser] = useState<User | null | undefined>(undefined); // undefined は確認中
  const [notice, setNotice] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);

  useEffect(() => {
    if (user !== undefined) return;
    let timer: number | undefined;
    let active = true;
    const check = () => fetchUser().then(
      (u) => { if (active) setUser(u); },
      () => {
        if (!active) return;
        setFailed(true);
        timer = window.setTimeout(check, 2_000);
      },
    );
    void check();
    return () => { active = false; window.clearTimeout(timer); };
  }, [user]);

  const signedOut = useCallback((message = 'ログアウトしたか、ログインが無効になりました。もう一度ログインしてください。') => {
    setNotice(message);
    setUser(null);
  }, []);
  const login = (u: User) => { setNotice(null); setUser(u); };

  if (user === undefined) {
    return <p className="loading" role="status">{failed ? 'サーバーに接続できません。自動で再試行します' : '読み込んでいます…'}</p>;
  }
  return user ? <Dashboard user={user} onSignedOut={signedOut} /> : <Login notice={notice} onLogin={login} />;
}

function Dashboard({ user: loggedIn, onSignedOut }: { user: User; onSignedOut: (message?: string) => void }) {
  const { snapshot, connection } = useMonitorStream(onSignedOut);
  const user = snapshot?.user ?? loggedIn; // 権限はログイン中にも変わる
  const [changing, setChanging] = useState(false);
  const [logoutError, setLogoutError] = useState<string | null>(null);
  const logout = async () => {
    const error = await post('/api/logout');
    if (error) setLogoutError(error);
    else onSignedOut();
  };
  const toasts = useToasts(snapshot);
  const live = connection === 'live';
  const count = (s: State) => snapshot?.devices.filter((d) => d.state === s).length ?? 0;

  return (
    <>
      <header className="top">
        <div>
          <h1>IoTデバイス監視</h1>
          <p className="muted">架空の機器によるデモです。実在の設備やデータとは関係ありません。</p>
        </div>
        <div className="account">
          <p className={`connection ${connection}`} role="status">
            <span aria-hidden="true" />{connectionLabel[connection]}
          </p>
          <p className="user">{user.name}（{roleLabel[user.role]}）</p>
          <button type="button" aria-expanded={changing} onClick={() => setChanging(!changing)}>パスワードの変更</button>
          <button type="button" onClick={() => void logout()}>ログアウト</button>
        </div>
      </header>

      <main>
        {changing && <PasswordForm onClose={() => setChanging(false)} onChanged={onSignedOut} />}
        {logoutError && <p className="banner" role="alert">{logoutError}</p>}
        {connection === 'lost' && (
          <p className="banner" role="alert">
            サーバーとの接続が切れています。自動で再接続します。
            {snapshot && `表示中の内容は ${timeOf(snapshot.now)} 時点のものです。`}
          </p>
        )}
        {!snapshot ? (
          connection === 'connecting' && <p className="loading">機器の状態を読み込んでいます…</p>
        ) : (
          <div className={live ? undefined : 'dimmed'}>
            <section aria-label="状態ごとの台数">
              <dl className="tiles">
                {tiles.map((t) => (
                  <div key={t.key} data-count={t.key}>
                    <dt><StatusIcon state={t.key === 'missing' && count('missing') === 0 ? 'waiting' : t.key} />{t.label}</dt>
                    <dd>
                      {snapshot.devices.filter((d) => t.states.includes(d.state)).length}<span>台</span>
                      {t.key === 'missing' && <p>初回待ち {count('waiting')}・途絶 {count('missing')}</p>}
                    </dd>
                  </div>
                ))}
              </dl>
            </section>

            <section aria-labelledby="devices-title">
              <div className="section-head">
                <h2 id="devices-title">機器の状態</h2>
                <p className="muted">
                  既定では{snapshot.limits.warningTemp}℃以上で警告、受信が{snapshot.limits.missingAfterMs / 1000}秒途絶えると未受信、
                  {snapshot.limits.offlineAfterMs / 1000}秒でオフライン
                </p>
              </div>
              <div className="grid-cards">
                {snapshot.devices.map((d) => {
                  const recent = snapshot.events.find((e) => e.deviceId === d.id);
                  return (
                    <DeviceCard
                      key={d.id}
                      device={d}
                      now={snapshot.now}
                      limits={snapshot.limits}
                      recovered={recent?.kind === 'recovered' && snapshot.now - recent.at < RECOVERED_MS}
                      live={live}
                      canOperate={user.role === 'admin'}
                      external={snapshot.clients.includes(d.id)}
                    />
                  );
                })}
              </div>
            </section>

            <NoticeList notices={snapshot.notices} devices={snapshot.devices} cooldownMs={snapshot.limits.noticeCooldownMs} readThrough={snapshot.readThrough} live={live} />
            <EventHistory events={snapshot.events} devices={snapshot.devices} />
            {user.role === 'admin' && <AdminPanel me={user.name} auditId={snapshot.auditId ?? 0} live={live} />}
          </div>
        )}
      </main>

      <div className="toasts" role="log" aria-live="polite" aria-label="新しい通知">
        {toasts.map((n) => (
          <div key={n.id} className="toast">
            <StatusIcon state={noticeState[n.kind]} />
            <div>
              <strong>{snapshot?.devices.find((d) => d.id === n.deviceId)?.name}</strong>
              <p>{describeNotice(n)}</p>
            </div>
          </div>
        ))}
      </div>
    </>
  );
}
