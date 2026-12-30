export type State = 'normal' | 'warning' | 'waiting' | 'missing' | 'offline';
export type Mode = 'normal' | 'hot' | 'down';

export interface Reading {
  temperature: number;
  at: number;
}

export interface Device {
  id: string;
  name: string;
  location: string;
  mode: Mode;
  state: State;
  stateSince: number;
  faultSince: number;
  lastSeen: number;
  history: Reading[];
  warningTemp?: number; // 省略時は limits.warningTemp
}

export interface MonitorEvent {
  id: number;
  deviceId: string;
  kind: 'started' | 'fault' | 'recovered';
  from: State;
  to: State;
  at: number;
  temperature?: number;
  durationMs?: number;
}

export type NoticeKind = 'warning' | 'missing' | 'offline' | 'recovered';

export interface Notice {
  id: number;
  deviceId: string;
  kind: NoticeKind;
  at: number;
  temperature?: number;
}

export interface User {
  name: string;
  role: 'admin' | 'viewer';
}

export interface Snapshot {
  now: number;
  startedAt: number;
  limits: { warningTemp: number; missingAfterMs: number; offlineAfterMs: number; noticeCooldownMs: number };
  devices: Device[];
  events: MonitorEvent[];
  notices: Notice[];
  user: User;
  readThrough: number;
  auditId?: number;
  clients: string[]; // 架空クライアントが送信する機器
}

export interface UserInfo extends User {
  disabled: boolean;
  sessions: number;
}

export interface Audit {
  id: number;
  at: number;
  actor?: string;
  action: string;
  target?: string;
  from?: string;
  to?: string;
}
