package main

import (
	"errors"
	"fmt"
)

// NoticeKind は通知の種類。
type NoticeKind string

const (
	NoticeWarning   NoticeKind = "warning"
	NoticeMissing   NoticeKind = "missing"
	NoticeOffline   NoticeKind = "offline"
	NoticeRecovered NoticeKind = "recovered"
)

const (
	// 同じ機器・同じ種類の通知を繰り返さない時間（提案値。README「通知」を参照）
	noticeCooldownMs = 60_000
	// 保持する通知の件数。6台×4種類が60秒ごとに通知しても、noticeCooldownMs より長い期間が残る。
	maxNotices = 200
)

// Notice は利用者への通知。このPCに保存して画面に表示するだけで、外部には送信しない。
type Notice struct {
	ID          int64      `json:"id"`
	DeviceID    string     `json:"deviceId"`
	Kind        NoticeKind `json:"kind"`
	At          int64      `json:"at"`
	Temperature *float64   `json:"temperature,omitempty"`
}

func (k NoticeKind) valid() bool {
	return k == NoticeWarning || k == NoticeMissing || k == NoticeOffline || k == NoticeRecovered
}

func noticeKindOf(s State) NoticeKind {
	if s.isFault() {
		return NoticeKind(s)
	}
	return NoticeRecovered
}

// buildNotice は、機器の状態が最後に通知した内容と違う場合に、新しい通知を返す。
//
// 状態が変わらない間は通知しない。同じ種類の通知から noticeCooldownMs がたっていなければ見送るが、
// Tick のたびに確認するため、見送った後も状態が続いていれば通知する。
// このため、最後の通知が実際の状態と食い違ったまま残ることはない。
func (p *persisted) buildNotice(d *Device, state State, temp *float64, now int64) *Notice {
	kind, last := noticeKindOf(state), d.Notified
	if last == "" {
		last = NoticeRecovered // まだ何も通知していない。正常であれば知らせることはない
	}
	if kind == last {
		return nil
	}
	for _, n := range p.Notices {
		if since := now - n.At; n.DeviceID == d.ID && n.Kind == kind && since >= 0 && since < noticeCooldownMs {
			return nil
		}
	}
	return &Notice{ID: p.NoticeID + 1, DeviceID: d.ID, Kind: kind, At: now, Temperature: temp}
}

func (n Notice) validate() error {
	switch {
	case n.ID <= 0:
		return fmt.Errorf("通知ID（%d）が不正です", n.ID)
	case !n.Kind.valid():
		return fmt.Errorf("通知の種類 %q が不正です", n.Kind)
	case !validTime(n.At):
		return errors.New("通知の日時が不正です")
	case n.Temperature != nil && !validTemp(*n.Temperature):
		return errors.New("通知の温度が不正です")
	}
	if err := State(n.Kind).checkMeasured(n.Temperature); err != nil {
		return fmt.Errorf("通知の%w", err)
	}
	return nil
}

func (p *persisted) validateNotices() error {
	var newest int64
	latest := map[string]bool{}
	for i, n := range p.Notices { // 新しい順
		if err := n.validate(); err != nil {
			return fmt.Errorf("notices[%d]: %w", i, err)
		}
		d := p.find(n.DeviceID)
		if d == nil {
			return fmt.Errorf("notices[%d]: %w: %q", i, errUnknownDevice, n.DeviceID)
		}
		if i == 0 {
			newest = n.ID
		} else if n.ID != p.Notices[i-1].ID-1 {
			return fmt.Errorf("notices[%d]: 通知IDが連続していません", i)
		}
		if !latest[n.DeviceID] && d.Notified != n.Kind {
			return fmt.Errorf("機器 %s の notified（%q）が最後の通知（%q）と一致しません", d.ID, d.Notified, n.Kind)
		}
		latest[n.DeviceID] = true
	}
	if newest != p.NoticeID {
		return fmt.Errorf("noticeId（%d）が最新の通知ID（%d）と一致しません", p.NoticeID, newest)
	}
	return nil
}
