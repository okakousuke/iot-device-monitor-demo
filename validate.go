package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// 保存データの日時として受け入れる範囲。負の値や、秒とミリ秒の取り違えを検出する。
var (
	minTime = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	maxTime = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
)

func validTime(ms int64) bool { return ms >= minTime && ms < maxTime }

func (s State) valid() bool {
	switch s {
	case StateNormal, StateWarning, StateWaiting, StateMissing, StateOffline:
		return true
	}
	return false
}

func (m Mode) valid() bool { return m == ModeNormal || m == ModeHot || m == ModeDown }

func (k EventKind) valid() bool { return k == KindStarted || k == KindFault || k == KindRecovered }

func validTemp(t float64) bool { return t >= minTemp && t <= maxTemp } // NaN は false になる

func validLimit(t float64) bool { return t > 0 && t <= maxTemp } // 警告のしきい値。保存データの 0 は既定値を表す

// checkMeasured は、正常・警告の状態が、温度と当時のしきい値 limit に一致するかを、受信時と同じ判定で確認する。
// 途絶・オフライン・初回待ちは温度では決まらないため、対象にしない。
func (s State) checkMeasured(temp *float64, limit float64) error {
	if s != StateNormal && s != StateWarning || s == received(temp, limit) {
		return nil
	}
	if temp == nil {
		return fmt.Errorf("状態 %q と測定値の有無が矛盾しています", s)
	}
	return fmt.Errorf("状態 %q と温度（%g℃）が矛盾しています", s, *temp)
}

// UnmarshalJSON は項目の欠落を検出する。欠落を0℃などの実在する値として扱わないため。
func (r *Reading) UnmarshalJSON(b []byte) error {
	var v struct {
		Temperature *float64 `json:"temperature"`
		At          *int64   `json:"at"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	if v.Temperature == nil || v.At == nil {
		return errors.New("測定値の temperature または at がありません")
	}
	*r = Reading{*v.Temperature, *v.At}
	return nil
}

// validate は読み込んだ全状態が、このプログラムが書き出しうる内容かどうかを確認する。
func (p *persisted) validate() error {
	if p.Seq < 0 || p.EventID < 0 {
		return errors.New("seq または eventId が負の値です")
	}
	roster := defaultState()
	seen := map[string]bool{}
	for i, d := range p.Devices {
		switch {
		case d == nil:
			return fmt.Errorf("devices[%d] が null です", i)
		case d.ID == "":
			return fmt.Errorf("devices[%d] の機器IDが空です", i)
		case seen[d.ID]:
			return fmt.Errorf("機器ID %q が重複しています", d.ID)
		case roster.find(d.ID) == nil:
			return fmt.Errorf("%w: %q", errUnknownDevice, d.ID)
		}
		seen[d.ID] = true
		if err := d.validate(); err != nil {
			return fmt.Errorf("機器 %s: %w", d.ID, err)
		}
	}
	for _, d := range roster.Devices {
		if !seen[d.ID] {
			return fmt.Errorf("機器 %s の情報がありません", d.ID)
		}
	}
	if p.Events == nil {
		return errors.New("events がありません")
	}
	var newest int64
	for i, e := range p.Events { // 新しい順
		if err := e.validate(); err != nil {
			return fmt.Errorf("events[%d]: %w", i, err)
		}
		if !seen[e.DeviceID] {
			return fmt.Errorf("events[%d]: %w: %q", i, errUnknownDevice, e.DeviceID)
		}
		if i == 0 {
			newest = e.ID
		} else if e.ID != p.Events[i-1].ID-1 {
			return fmt.Errorf("events[%d]: 履歴IDが連続していません", i)
		}
	}
	if newest != p.EventID {
		return fmt.Errorf("eventId（%d）が最新の履歴ID（%d）と一致しません", p.EventID, newest)
	}
	if err := p.validateNotices(); err != nil {
		return err
	}
	return p.validateAudits()
}

func (d *Device) validate() error {
	if d.Name == "" || d.Location == "" {
		return errors.New("名前または場所がありません")
	}
	if !d.Mode.valid() {
		return fmt.Errorf("動作モード %q が不正です", d.Mode)
	}
	if !d.State.valid() {
		return fmt.Errorf("状態 %q が不正です", d.State)
	}
	if d.Notified != "" && !d.Notified.valid() {
		return fmt.Errorf("notified %q が不正です", d.Notified)
	}
	for _, v := range []struct {
		name string
		at   int64
	}{{"stateSince", d.StateSince}, {"faultSince", d.FaultSince}, {"lastSeen", d.LastSeen}} {
		if v.at != 0 && !validTime(v.at) {
			return fmt.Errorf("%s の日時（%d）が不正です", v.name, v.at)
		}
	}
	if d.WarningTemp != 0 && !validLimit(d.WarningTemp) {
		return fmt.Errorf("警告のしきい値（%g）が不正です", d.WarningTemp)
	}
	if err := d.Link.validate(); err != nil {
		return err
	}
	if d.History == nil {
		return errors.New("history がありません")
	}
	for i, r := range d.History {
		if !validTemp(r.Temperature) || !validTime(r.At) {
			return fmt.Errorf("history[%d] の温度または日時が不正です", i)
		}
	}
	// 状態と他の項目の食い違い
	switch {
	case d.State.isFault() != (d.FaultSince != 0):
		return fmt.Errorf("状態 %q と faultSince（%d）が矛盾しています", d.State, d.FaultSince)
	case d.StateSince == 0 && d.State != StateWaiting:
		return fmt.Errorf("状態 %q の開始日時がありません", d.State)
	case d.LastSeen == 0 && (d.State != StateWaiting || len(d.History) > 0):
		return errors.New("受信済みの機器に lastSeen がありません")
	case d.State == StateWaiting && len(d.History) > 0:
		return fmt.Errorf("状態 %q と測定値の有無が矛盾しています", d.State)
	}
	return d.State.checkMeasured(d.temperature(), d.WarningTemp)
}

func (e Event) validate() error {
	switch {
	case e.ID <= 0:
		return fmt.Errorf("履歴ID（%d）が不正です", e.ID)
	case !e.Kind.valid():
		return fmt.Errorf("履歴の種別 %q が不正です", e.Kind)
	case !e.From.valid() || !e.To.valid():
		return fmt.Errorf("履歴の状態（%q → %q）が不正です", e.From, e.To)
	case !validTime(e.At) || e.DurationMs < 0:
		return errors.New("履歴の日時または継続時間が不正です")
	case e.Temperature != nil && !validTemp(*e.Temperature):
		return errors.New("履歴の温度が不正です")
	case e.WarningTemp != 0 && !validLimit(e.WarningTemp):
		return errors.New("履歴のしきい値が不正です")
	}
	if err := e.To.checkMeasured(e.Temperature, e.WarningTemp); err != nil {
		return fmt.Errorf("履歴の%w", err)
	}
	return nil
}

// validate はジャーナルの1行を確認する。機器IDの登録の有無は反映時に確認する。
func (e Entry) validate() error {
	switch {
	case e.Seq <= 0:
		return fmt.Errorf("通し番号（%d）が不正です", e.Seq)
	case !e.changesDevice() && e.Audit == nil && e.Read == nil:
		return errors.New("変更の内容がありません")
	case e.SeenAt != 0 && !validTime(e.SeenAt):
		return fmt.Errorf("受信日時（%d）が不正です", e.SeenAt)
	case e.Temperature != nil && (e.SeenAt == 0 || !validTemp(*e.Temperature)):
		return errors.New("温度が不正です")
	case e.Mode != "" && !e.Mode.valid():
		return fmt.Errorf("動作モード %q が不正です", e.Mode)
	case e.WarningTemp != 0 && !validLimit(e.WarningTemp):
		return fmt.Errorf("警告のしきい値（%g）が不正です", e.WarningTemp)
	}
	if e.Link != nil {
		if err := e.Link.validate(); err != nil {
			return err
		}
	}
	if e.Notice != nil {
		if err := e.Notice.validate(); err != nil {
			return err
		}
		if e.Notice.DeviceID != e.DeviceID {
			return fmt.Errorf("通知の機器ID %q が %q と一致しません", e.Notice.DeviceID, e.DeviceID)
		}
	}
	if e.Audit != nil {
		if err := e.Audit.validate(); err != nil {
			return err
		}
	}
	if e.Read != nil {
		if err := e.Read.validate(); err != nil {
			return err
		}
	}
	for _, ev := range e.Events {
		if err := ev.validate(); err != nil {
			return err
		}
		if ev.DeviceID != e.DeviceID {
			return fmt.Errorf("履歴の機器ID %q が %q と一致しません", ev.DeviceID, e.DeviceID)
		}
	}
	return nil
}
