import type { User } from './types';

/** 成功すれば null、失敗すれば利用者に見せる説明を返す。 */
export async function post(path: string, body?: unknown): Promise<string | null> {
  try {
    const res = await fetch(path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: AbortSignal.timeout(10_000),
    });
    if (res.ok) return null;
    const v = (await res.json().catch(() => null)) as { error?: string } | null;
    return v?.error ?? '処理できませんでした';
  } catch {
    return 'サーバーに接続できないため、処理できませんでした';
  }
}

/** ログイン中の利用者を返す。ログインしていなければ null。接続できなければ例外になる。 */
export async function fetchUser(): Promise<User | null> {
  const res = await fetch('/api/session', { signal: AbortSignal.timeout(5_000) });
  if (!res.ok) throw new Error(String(res.status));
  return ((await res.json()) as { user: User | null }).user;
}
