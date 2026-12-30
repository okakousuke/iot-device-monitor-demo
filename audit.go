package main

import (
	"errors"
	"fmt"
)

// Action は記録する操作の種類。
type Action string

const (
	// 利用者が自分について行う操作
	ActLogin          Action = "login"
	ActLogout         Action = "logout"
	ActLoginLocked    Action = "login.locked" // ログインの失敗が続き、一時的に受け付けなくなった
	ActPasswordChange Action = "password.change"
	// 管理者の操作と、利用者情報の作成
	ActAuthInit      Action = "auth.init"    // auth.json を新しく作った。Actor は空
	ActSessionsEnd   Action = "sessions.end" // -end-sessions を付けて起動した。Actor は空
	ActUserCreate    Action = "user.create"
	ActUserRole      Action = "user.role"
	ActUserDisable   Action = "user.disable"
	ActUserEnable    Action = "user.enable"
	ActPasswordReset Action = "password.reset"
	ActSimulatorMode Action = "simulator.mode"
	ActDeviceSource  Action = "device.source"    // 機器の送信元の変更と、接続キーの発行
	ActDeviceLimit   Action = "device.threshold" // 警告のしきい値の変更
)

// personal は、管理者でなくても繰り返せる操作かどうかを返す。
func (a Action) personal() bool {
	return a == ActLogin || a == ActLogout || a == ActLoginLocked || a == ActPasswordChange
}

func (a Action) valid() bool {
	switch a {
	case ActAuthInit, ActSessionsEnd, ActUserCreate, ActUserRole, ActUserDisable, ActUserEnable, ActPasswordReset, ActSimulatorMode, ActDeviceSource, ActDeviceLimit:
		return true
	}
	return a.personal()
}

// 保持する件数。ログインの繰り返しで管理操作の記録が押し出されないよう、別々に数える。
const (
	maxPersonalAudits = 500
	maxAdminAudits    = 1_000
)

// Audit は操作の記録。パスワード、トークン、存在しない利用者名（パスワードの誤入力を含みうる）は入れない。
type Audit struct {
	ID     int64  `json:"id"`
	At     int64  `json:"at"`
	Actor  string `json:"actor,omitempty"` // 操作した利用者
	Action Action `json:"action"`
	Target string `json:"target,omitempty"` // 対象の利用者名または機器ID
	From   string `json:"from,omitempty"`   // 変更前の権限、動作モード、送信元、しきい値
	To     string `json:"to,omitempty"`     // 変更後
	// Seq は auth.json の変更に伴う記録の通し番号。二重に記録しないために使う。ほかの記録では 0
	Seq int64 `json:"seq,omitempty"`
}

func (a Audit) validate() error {
	switch {
	case a.ID <= 0 || a.Seq < 0:
		return fmt.Errorf("操作の記録の番号（%d, %d）が不正です", a.ID, a.Seq)
	case !a.Action.valid():
		return fmt.Errorf("操作の種類 %q が不正です", a.Action)
	case !validTime(a.At):
		return errors.New("操作の記録の日時が不正です")
	case (a.Actor == "") != (a.Action == ActAuthInit || a.Action == ActSessionsEnd || a.Action == ActLoginLocked):
		return fmt.Errorf("操作 %q と操作した利用者の有無が矛盾しています", a.Action)
	}
	return nil
}

// addAudit は記録を加え、種類ごとの上限を超えた古いものを除く。
func (p *persisted) addAudit(a Audit) {
	p.AuditID, p.AuthSeq = a.ID, max(p.AuthSeq, a.Seq)
	kept := []Audit{a}
	n := map[bool]int{a.Action.personal(): 1}
	for _, old := range p.Audits {
		k := old.Action.personal()
		if n[k]++; n[k] <= auditLimit(k) {
			kept = append(kept, old)
		}
	}
	p.Audits = kept
}

func auditLimit(personal bool) int {
	if personal {
		return maxPersonalAudits
	}
	return maxAdminAudits
}

func (p *persisted) validateAudits() error {
	if p.AuthSeq < 0 {
		return errors.New("authSeq が負の値です")
	}
	n := map[bool]int{}
	var newest int64
	for i, a := range p.Audits { // 新しい順
		if err := a.validate(); err != nil {
			return fmt.Errorf("audits[%d]: %w", i, err)
		}
		if a.Seq > p.AuthSeq {
			return fmt.Errorf("audits[%d]: 番号（%d）が authSeq（%d）を超えています", i, a.Seq, p.AuthSeq)
		}
		if i == 0 {
			newest = a.ID
		} else if a.ID >= p.Audits[i-1].ID {
			return fmt.Errorf("audits[%d]: 記録IDが新しい順になっていません", i)
		}
		n[a.Action.personal()]++
	}
	if newest != p.AuditID {
		return fmt.Errorf("auditId（%d）が最新の記録ID（%d）と一致しません", p.AuditID, newest)
	}
	// IDの欠番は、種類ごとの上限に達して古い記録を除いた場合にだけ生じる
	if int64(len(p.Audits)) != p.AuditID && n[true] < maxPersonalAudits && n[false] < maxAdminAudits {
		return errors.New("操作の記録が欠けています")
	}
	return nil
}

// Record は操作を記録する。同じ Seq の記録がすでにあれば、何もしない。
func (m *Monitor) Record(a Audit) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if a.Seq != 0 && a.Seq <= m.p.AuthSeq {
		return nil
	}
	a.ID = m.p.AuditID + 1
	return m.commit(Entry{Audit: &a})
}

// Audits は操作の記録を新しい順に返す。
func (m *Monitor) Audits() []Audit {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.p.Audits // 追加のたびに作り直すため、返した内容は変わらない
}
