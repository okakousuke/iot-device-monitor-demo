import { useState, type FormEvent } from 'react';
import { fetchUser, post } from './api';
import type { User } from './types';

export function Login({ notice, onLogin }: { notice: string | null; onLogin: (user: User) => void }) {
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (busy) return;
    const form = e.currentTarget;
    const data = new FormData(form);
    setBusy(true);
    setError(null);
    let message = await post('/api/login', { username: data.get('username'), password: data.get('password') });
    if (!message) {
      const user = await fetchUser().catch(() => null);
      if (user) return onLogin(user);
      message = 'ログインの状態を確認できませんでした。もう一度お試しください';
    }
    setBusy(false);
    setError(message);
    const password = form.elements.namedItem('password') as HTMLInputElement;
    password.value = '';
    password.focus();
  };

  return (
    <main className="login">
      <h1>IoTデバイス監視</h1>
      <p className="muted">架空の機器によるデモです。初期パスワードは、初回起動時にサーバーの端末に表示されます。</p>
      {notice && <p className="banner" role="status">{notice}</p>}
      <form onSubmit={(e) => void submit(e)}>
        <label>ユーザー名<input name="username" autoComplete="username" autoCapitalize="none" required autoFocus /></label>
        <label>パスワード<input name="password" type="password" autoComplete="current-password" required /></label>
        {error && <p className="error" role="alert">{error}</p>}
        <button type="submit" aria-disabled={busy}>{busy ? '確認しています…' : 'ログイン'}</button>
      </form>
    </main>
  );
}
