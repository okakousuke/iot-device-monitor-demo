import type { MonitorEvent, Notice, NoticeKind, State } from './types';

export const stateLabel: Record<State, string> = {
  normal: '正常',
  warning: '警告',
  waiting: '未受信（初回待ち）',
  missing: '未受信（途絶）',
  offline: 'オフライン',
};

export const timeOf = (ms: number) =>
  new Date(ms).toLocaleTimeString('ja-JP', { hour: '2-digit', minute: '2-digit', second: '2-digit' });

export const dateTimeOf = (ms: number) =>
  new Date(ms).toLocaleString('ja-JP', {
    month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit',
  });

export function durationOf(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}秒`;
  if (s < 3600) return `${Math.floor(s / 60)}分${s % 60}秒`;
  if (s < 86400) return `${Math.floor(s / 3600)}時間${Math.floor((s % 3600) / 60)}分`;
  return `${Math.floor(s / 86400)}日${Math.floor((s % 86400) / 3600)}時間`;
}

export function describeEvent(e: MonitorEvent): string {
  const temp = e.temperature === undefined ? '' : `${e.temperature.toFixed(1)}℃`;
  if (e.kind === 'started') {
    return e.to === 'warning' ? `受信を開始しました。温度が警告域です（${temp}）` : '受信を開始しました';
  }
  if (e.kind === 'recovered') {
    const what = e.to === 'waiting' ? '通信が復旧しました。温度の受信を待っています' : '正常に復旧しました';
    return `${what}（異常の継続時間 ${durationOf(e.durationMs ?? 0)}）`;
  }
  if (e.to === 'missing') return '受信が途絶えています';
  if (e.to === 'offline') return '通信断と判定しました';
  return e.from === 'normal' ? `温度が警告域に入りました（${temp}）` : `通信は回復しましたが、温度が警告域です（${temp}）`;
}

export const noticeState: Record<NoticeKind, State> = {
  warning: 'warning', missing: 'missing', offline: 'offline', recovered: 'normal',
};

export function describeNotice(n: Notice): string {
  switch (n.kind) {
    case 'warning': return `温度が警告域です（${n.temperature?.toFixed(1)}℃）`;
    case 'missing': return '受信が途絶えています';
    case 'offline': return 'オフラインと判定しました';
    case 'recovered': return '復旧しました';
  }
}
