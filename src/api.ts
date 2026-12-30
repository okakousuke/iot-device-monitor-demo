import type { User } from './types';

type Result<T> = { value: T; error: null } | { value: null; error: string };

/** body を指定すると POST、省略すると GET で要求する。失敗すれば、利用者に見せる説明を error に入れる。 */
export async function request<T>(path: string, body?: unknown): Promise<Result<T>> {
  try {
    const res = await fetch(path, {
      method: body === undefined ? 'GET' : 'POST',
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: AbortSignal.timeout(10_000),
    });
    const v = (await res.json().catch(() => null)) as (T & { error?: string }) | null;
    if (res.ok) return { value: v as T, error: null };
    return { value: null, error: v?.error ?? '処理できませんでした' };
  } catch {
    return { value: null, error: 'サーバーに接続できないため、処理できませんでした' };
  }
}

/** 値を返さない操作を行う。成功すれば null、失敗すれば説明を返す。 */
export const post = async (path: string, body: unknown = {}) => (await request(path, body)).error;

/** ログイン中の利用者を返す。ログインしていなければ null。接続できなければ例外になる。 */
export async function fetchUser(): Promise<User | null> {
  const res = await fetch('/api/session', { signal: AbortSignal.timeout(5_000) });
  if (!res.ok) throw new Error(String(res.status));
  return ((await res.json()) as { user: User | null }).user;
}
