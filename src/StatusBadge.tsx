import { stateLabel } from './format';
import type { State } from './types';

const icons: Record<State, string> = {
  normal: 'M4.5 8.2 7 10.7 11.6 5.6',
  warning: 'M8 4.2v4.6M8 11.4v.2',
  waiting: 'M5 8h.1M8 8h.1M11 8h.1',
  missing: 'M5 8h6',
  offline: 'M5.4 5.4l5.2 5.2M10.6 5.4l-5.2 5.2',
};

export function StatusIcon({ state }: { state: State }) {
  return (
    <svg className={`status-icon ${state}`} viewBox="0 0 16 16" aria-hidden="true">
      <circle cx="8" cy="8" r="8" />
      <path d={icons[state]} />
    </svg>
  );
}

export function StatusBadge({ state }: { state: State }) {
  return (
    <span className={`badge ${state}`}>
      <StatusIcon state={state} />
      {stateLabel[state]}
    </span>
  );
}
