import { useState, type FormEvent } from 'react';
import { post } from './api';

export function PasswordForm({ onClose, onChanged }: { onClose: () => void; onChanged: (message: string) => void }) {
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const submit = async (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (busy) return;
    const data = new FormData(e.currentTarget);
    if (data.get('new') !== data.get('confirm')) {
      setError('新しいパスワードと確認用の入力が一致しません');
      return;
    }
    setBusy(true);
    const message = await post('/api/password', { currentPassword: data.get('current'), newPassword: data.get('new') });
    setBusy(false);
    setError(message);
    if (!message) onChanged('パスワードを変更しました。新しいパスワードでログインしてください。');
  };

  return (
    <form className="panel password-form" aria-label="パスワードの変更" onSubmit={(e) => void submit(e)}>
      <p className="muted">12文字以上にしてください。変更すると、すべての画面からログアウトします。</p>
      <label>現在のパスワード<input name="current" type="password" autoComplete="current-password" required autoFocus /></label>
      <label>新しいパスワード<input name="new" type="password" autoComplete="new-password" minLength={12} required /></label>
      <label>新しいパスワード（確認）<input name="confirm" type="password" autoComplete="new-password" required /></label>
      {error && <p className="error" role="alert">{error}</p>}
      <div className="row">
        <button type="submit" aria-disabled={busy}>{busy ? '変更しています…' : '変更する'}</button>
        <button type="button" onClick={onClose}>やめる</button>
      </div>
    </form>
  );
}
