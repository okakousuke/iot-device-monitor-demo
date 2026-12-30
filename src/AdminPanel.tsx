import { useEffect, useState, type FormEvent } from 'react';
import { post, request } from './api';
import { dateTimeOf, describeAudit, roleLabel } from './format';
import type { Audit, User, UserInfo } from './types';

const PAGE = 20;
const roles = Object.entries(roleLabel) as [User['role'], string][];

/** 管理者だけに表示する。操作が記録されるたびに（auditId が変わるたびに）読み直す。 */
export function AdminPanel({ me, auditId, live }: { me: string; auditId: number; live: boolean }) {
  const [users, setUsers] = useState<UserInfo[]>([]);
  const [audits, setAudits] = useState<Audit[]>([]);
  const [limit, setLimit] = useState(PAGE);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  // 発行したパスワードは、この変数にだけ持つ。閉じるか画面を離れると、もう一度表示することはできない
  const [issued, setIssued] = useState<{ name: string; password: string } | null>(null);

  useEffect(() => {
    if (!live) return;
    let active = true;
    void Promise.all([request<{ users: UserInfo[] }>('/api/users'), request<{ audits: Audit[] }>('/api/audit')]).then(([u, a]) => {
      if (!active) return;
      if (u.value) setUsers(u.value.users);
      if (a.value) setAudits(a.value.audits);
      if (u.error ?? a.error) setError(u.error ?? a.error);
    });
    return () => { active = false; };
  }, [auditId, live]);

  const run = async (action: () => Promise<string | null>) => {
    if (busy) return false;
    setBusy(true);
    const message = await action();
    setError(message);
    setBusy(false);
    return !message;
  };
  const issue = (path: string, name: string, body: object) => run(async () => {
    setIssued(null);
    const { value, error: message } = await request<{ password: string }>(path, body);
    if (value) setIssued({ name, password: value.password });
    return message;
  });

  const add = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const form = e.currentTarget;
    const data = new FormData(form);
    const username = String(data.get('username'));
    if (await issue('/api/users', username, { username, role: data.get('role') })) form.reset();
  };
  const reset = (name: string) => {
    if (window.confirm(`${name} のパスワードを再発行しますか？ 今のパスワードは使えなくなり、ログイン中の画面も終わります。`)) {
      void issue('/api/users/password', name, { username: name });
    }
  };
  const setDisabled = (name: string, disabled: boolean) => {
    if (!disabled || window.confirm(`${name} を失効させますか？ ログイン中の画面もすぐに終わります。`)) {
      void run(() => post('/api/users/disabled', { username: name, disabled }));
    }
  };

  return (
    <>
      <section className="history users" aria-labelledby="users-title">
        <div className="section-head">
          <h2 id="users-title">利用者の管理</h2>
          <p className="muted">変更はログイン中の画面にもすぐ反映されます。自分の権限や有効・無効は変更できません</p>
        </div>
        {error && <p className="error" role="alert">{error}</p>}
        {issued && (
          <div className="issued" role="status">
            <p>{issued.name} のパスワード：<code>{issued.password}</code></p>
            <p className="muted">この1回だけ表示します。本人に伝え、ログイン後に変更してもらってください。</p>
            <button type="button" onClick={() => setIssued(null)}>閉じる</button>
          </div>
        )}
        <div className="table-wrap" tabIndex={0} role="region" aria-labelledby="users-title">
          <table>
            <thead>
              <tr><th scope="col">ユーザー名</th><th scope="col">権限</th><th scope="col">状態</th><th scope="col">操作</th></tr>
            </thead>
            <tbody>
              {users.map((u) => (
                <tr key={u.name} data-user={u.name}>
                  <td>{u.name}{u.name === me && <span className="muted">（自分）</span>}</td>
                  <td>
                    {u.name === me ? roleLabel[u.role] : (
                      <select
                        aria-label={`${u.name} の権限`} value={u.role} disabled={!live || busy}
                        onChange={(e) => void run(() => post('/api/users/role', { username: u.name, role: e.target.value }))}
                      >
                        {roles.map(([value, label]) => <option key={value} value={value}>{label}</option>)}
                      </select>
                    )}
                  </td>
                  <td className="nowrap">{u.disabled ? '失効' : u.sessions > 0 ? `ログイン中（${u.sessions}）` : '有効'}</td>
                  <td>
                    {u.name !== me && (
                      <div className="row">
                        <button type="button" disabled={!live || busy} onClick={() => setDisabled(u.name, !u.disabled)}>
                          {u.disabled ? '有効に戻す' : '失効させる'}
                        </button>
                        <button type="button" disabled={!live || busy} onClick={() => reset(u.name)}>パスワードを再発行</button>
                      </div>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        <form className="panel add-user" aria-label="利用者の追加" onSubmit={(e) => void add(e)}>
          <div className="row">
            <label>追加するユーザー名
              <input name="username" autoComplete="off" autoCapitalize="none" maxLength={32} pattern="[a-z0-9][a-z0-9._\-]*" title="英小文字、数字、. _ - を使えます。先頭は英小文字か数字です" required />
            </label>
            <label>権限
              <select name="role" defaultValue="viewer">
                {roles.map(([value, label]) => <option key={value} value={value}>{label}</option>)}
              </select>
            </label>
            <button type="submit" disabled={!live || busy}>追加する</button>
          </div>
        </form>
      </section>

      <section className="history audits" aria-labelledby="audits-title">
        <div className="section-head">
          <h2 id="audits-title">操作の記録</h2>
          <p className="muted">管理者にだけ表示します。管理操作は直近1,000件、ログインなどは直近500件を残します</p>
        </div>
        <div className="table-wrap" tabIndex={0} role="region" aria-labelledby="audits-title">
          <table>
            <thead>
              <tr><th scope="col">日時</th><th scope="col">利用者</th><th scope="col">内容</th></tr>
            </thead>
            <tbody>
              {audits.slice(0, limit).map((a) => (
                <tr key={a.id} data-audit={a.action}>
                  <td className="num">{dateTimeOf(a.at)}</td>
                  <td>{a.actor ?? <span className="muted">（システム）</span>}</td>
                  <td>{describeAudit(a)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        {audits.length > limit && (
          <button type="button" onClick={() => setLimit(limit + PAGE)}>さらに表示（残り{audits.length - limit}件）</button>
        )}
      </section>
    </>
  );
}
