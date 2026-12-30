import { useEffect, useState } from 'react';
import { fetchUser } from './api';
import type { Snapshot } from './types';

export type Connection = 'connecting' | 'live' | 'lost';

const STALL_MS = 8_000; // サーバーは2秒以内の間隔で送信するため、これを超えたら切断とみなす
const RETRY_MS = 2_000;

function parse(data: string): Snapshot | null {
  try {
    const v = JSON.parse(data) as Partial<Snapshot>;
    return typeof v.now === 'number' && v.limits && Array.isArray(v.devices) && Array.isArray(v.events) && Array.isArray(v.notices) && v.user
      ? (v as Snapshot)
      : null;
  } catch {
    return null;
  }
}

/**
 * SSEで全状態を受信する。切断や無応答を検知したら自動で再接続する。
 * セッションが無効になっていた場合は onSignedOut を呼ぶ（再レンダリングで変わらない関数を渡す）。
 */
export function useMonitorStream(onSignedOut: () => void) {
  const [snapshot, setSnapshot] = useState<Snapshot | null>(null);
  const [connection, setConnection] = useState<Connection>('connecting');

  useEffect(() => {
    let source: EventSource | undefined;
    let timer: number | undefined;

    const reconnectAfter = (ms: number) => {
      window.clearTimeout(timer);
      timer = window.setTimeout(() => {
        // ブラウザー標準の再接続は503などで止まるため、毎回つなぎ直す
        setConnection('lost');
        open();
      }, ms);
    };

    const open = () => {
      source?.close();
      const es = new EventSource('/api/events');
      source = es;
      reconnectAfter(STALL_MS);
      es.addEventListener('snapshot', (e) => {
        if (source !== es) return;
        const next = parse((e as MessageEvent<string>).data);
        if (!next) return;
        setSnapshot(next);
        setConnection('live');
        reconnectAfter(STALL_MS);
      });
      es.onerror = () => {
        if (source !== es) return;
        es.close();
        setConnection('lost');
        reconnectAfter(RETRY_MS);
        // SSEのエラーからは理由が分からないため、ログアウトや期限切れかどうかを確認する
        fetchUser().then((user) => { if (!user && source) onSignedOut(); }, () => {});
      };
    };

    open();
    return () => {
      window.clearTimeout(timer);
      source?.close();
      source = undefined;
    };
  }, [onSignedOut]);

  return { snapshot, connection };
}
