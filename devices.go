package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
)

// 機器からの入力の境界。内蔵シミュレーターも架空クライアントも、機器ごとに接続を始めて番号を受け取り、
// 測定に通し番号と経過時間を付けて送る。仕様は README「機器からの送信」を参照。

const (
	maxAgeMs = 24 * 60 * 60 * 1000 // 受け付ける測定の古さの上限
	maxSeq   = 1_000_000_000_000   // 通し番号の上限。欠損の合計があふれない範囲にする
)

var (
	errSessionEnded = errors.New("この接続は終わっています。同じ機器で新しい接続が始まりました")
	errBadTelemetry = fmt.Errorf("session と seq は1以上、ageMs は0〜%d の整数で指定してください", maxAgeMs)
	errBadSource    = errors.New("source は simulator / client のいずれかを指定してください")
	errBadLimit     = fmt.Errorf("warningTemp は0より大きく%g以下の数値で指定してください", maxTemp)
	errClientDevice = errors.New("この機器は架空クライアントが送信しているため、シミュレーターでは操作できません")
)

// Telemetry は機器からの1件の送信。Temperature がなければハートビートとして扱う。
type Telemetry struct {
	DeviceID    string
	Session     int64 // OpenSession で受け取った番号
	Seq         int64 // 接続ごとに1から始まり、測定のたびに1ずつ増える番号。再送では変えない
	AgeMs       int64 // 測定してから送信するまでの経過時間。機器の時計が合っていなくても使える
	Temperature *float64
}

// Link は機器ごとの受信の位置。
type Link struct {
	Session int64 `json:"session"` // 最後に始まった接続の番号
	Seq     int64 `json:"seq"`     // その接続で最後に反映した番号
	Missed  int64 `json:"missed"`  // 届かないまま番号が飛んだ件数。全接続の合計
}

func (l Link) validate() error {
	if l.Session < 0 || l.Seq < 0 || l.Seq > maxSeq || l.Missed < 0 || l.Session == 0 && (l.Seq != 0 || l.Missed != 0) {
		return fmt.Errorf("受信の番号（%+v）が不正です", l)
	}
	return nil
}

// follows は、prev の次に記録される内容として正しいかどうかを返す。
func (l Link) follows(prev Link) bool {
	if l.Seq == 0 {
		return l == Link{Session: prev.Session + 1, Missed: prev.Missed}
	}
	return l.Session == prev.Session && l.Seq > prev.Seq && l.Missed == prev.Missed+l.Seq-prev.Seq-1
}

func (e Entry) opensSession() bool { return e.Link != nil && e.Link.Seq == 0 }

// OpenSession は機器の新しい接続を始めて、番号を返す。以前の接続からの送信は、以後受け付けない。
func (m *Monitor) OpenSession(id string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.p.find(id)
	if d == nil {
		return 0, errUnknownDevice
	}
	l := Link{Session: d.Link.Session + 1, Missed: d.Link.Missed}
	return l.Session, m.commit(Entry{DeviceID: id, Link: &l})
}

// Ingest は機器からの送信を受け付ける。反映済みか追い越された番号なら、何も変えずに false を返す。
func (m *Monitor) Ingest(t Telemetry) (accepted bool, err error) {
	if t.Session < 1 || t.Seq < 1 || t.Seq > maxSeq || t.AgeMs < 0 || t.AgeMs > maxAgeMs {
		return false, errBadTelemetry
	}
	return m.receive(t)
}

// SetThreshold は警告のしきい値を変更し、操作した利用者とともに記録する。
// 受信が続いている機器は、最新の温度ですぐに判定し直す。過去の履歴と通知は変えない。
func (m *Monitor) SetThreshold(id string, limit float64, actor string) error {
	if !validLimit(limit) {
		return errBadLimit
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.p.find(id)
	if d == nil {
		return errUnknownDevice
	}
	before := d.limit()
	if before == limit {
		return nil
	}
	now, next := m.now(), *d
	next.WarningTemp = limit
	e := Entry{DeviceID: id, WarningTemp: limit, Audit: &Audit{
		ID: m.p.AuditID + 1, At: now, Actor: actor, Action: ActDeviceLimit,
		Target: id, From: formatTemp(before), To: formatTemp(limit),
	}}
	if s := received(d.temperature(), limit); s != d.State && (d.State == StateNormal || d.State == StateWarning) {
		// 途絶の判定が Tick より先になっても、復旧までの時間は途絶の開始から数える
		ts := m.overdue(d, now)
		if len(ts) == 0 {
			ts = []transition{{s, now}}
		}
		e.Events = m.buildEvents(&next, d.temperature(), ts)
		e.Notice = m.p.buildNotice(&next, ts[len(ts)-1].to, d.temperature(), now)
	}
	return m.commit(e)
}

func formatTemp(t float64) string { return strconv.FormatFloat(t, 'f', -1, 64) }

// Source は機器の送信元。
type Source string

const (
	SourceSimulator Source = "simulator" // 内蔵シミュレーター
	SourceClient    Source = "client"    // 接続キーを持つ架空クライアント
)

// DeviceKey は架空クライアントが送信する機器の接続キー。キーそのものは保存せず、ハッシュだけを持つ。
type DeviceKey struct {
	DeviceID string `json:"deviceId"`
	KeyHash  string `json:"keyHash"`
}

func validateDeviceKeys(keys []DeviceKey) error {
	roster, seen := defaultState(), map[string]bool{}
	for i, k := range keys {
		if roster.find(k.DeviceID) == nil || seen[k.DeviceID] || len(k.KeyHash) != 2*sha256.Size {
			return fmt.Errorf("deviceKeys[%d] が不正です", i)
		}
		seen[k.DeviceID] = true
	}
	return nil
}

func (a *Auth) deviceKey(id string) int {
	return slices.IndexFunc(a.data.DeviceKeys, func(k DeviceKey) bool { return k.DeviceID == id })
}

// SetSource は機器の送信元を変更する。client なら、呼び出すたびに新しい接続キーを発行して返し、以前のキーを無効にする。
// simulator ならキーを消す。どちらも同じ機器へ同時に送ることはない。
func (a *Auth) SetSource(token, id string, source Source) (key string, err error) {
	if source != SourceSimulator && source != SourceClient {
		return "", errBadSource
	}
	if defaultState().find(id) == nil {
		return "", errUnknownDevice
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	actor, err := a.admin(token)
	if err != nil {
		return "", err
	}
	from := SourceSimulator
	if a.deviceKey(id) >= 0 {
		from = SourceClient
	} else if source == SourceSimulator {
		return "", nil
	}
	if source == SourceClient {
		key = rand.Text()
	}
	err = a.commit(Audit{Actor: actor, Action: ActDeviceSource, Target: id, From: string(from), To: string(source)}, func(d *authData) {
		d.DeviceKeys = slices.DeleteFunc(slices.Clone(d.DeviceKeys), func(k DeviceKey) bool { return k.DeviceID == id })
		if key != "" {
			d.DeviceKeys = append(d.DeviceKeys, DeviceKey{id, hashToken(key)})
		}
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// clients は、架空クライアントが送信する機器を返す。
func (a *Auth) clients() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := []string{}
	for _, k := range a.data.DeviceKeys {
		ids = append(ids, k.DeviceID)
	}
	return ids
}

// deviceFor は、接続キーが使える機器を返す。内蔵シミュレーターなら id は空になる。
func (a *Auth) deviceFor(key string) (id string, ok bool) {
	if subtle.ConstantTimeCompare([]byte(key), []byte(a.deviceToken)) == 1 {
		return "", true
	}
	h := hashToken(key)
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, k := range a.data.DeviceKeys {
		if k.KeyHash == h {
			return k.DeviceID, true
		}
	}
	return "", false
}

// feeds は、deviceFor が返した送信元 name が、機器 id として送信できるかどうかを返す。
func (a *Auth) feeds(name, id string) bool {
	if name != "" {
		return name == id
	}
	return !slices.Contains(a.clients(), id)
}

func deviceRoutes(mux *http.ServeMux, m *Monitor, a *Auth) {
	mux.HandleFunc("POST /api/device/session", action(a, func(_ *http.Request, name string, v struct {
		DeviceID string `json:"deviceId"`
	}) (any, error) {
		if !a.feeds(name, v.DeviceID) {
			return nil, errForbidden
		}
		n, err := m.OpenSession(v.DeviceID)
		if err != nil {
			return nil, err
		}
		return map[string]int64{"session": n}, nil
	}, RoleDevice))
	mux.HandleFunc("POST /api/device/telemetry", action(a, func(_ *http.Request, name string, v struct {
		DeviceID    string   `json:"deviceId"`
		Session     int64    `json:"session"`
		Seq         int64    `json:"seq"`
		AgeMs       *int64   `json:"ageMs"`
		Temperature *float64 `json:"temperature"`
	}) (any, error) {
		if !a.feeds(name, v.DeviceID) {
			return nil, errForbidden
		}
		if v.AgeMs == nil {
			return nil, errBadTelemetry
		}
		accepted, err := m.Ingest(Telemetry{v.DeviceID, v.Session, v.Seq, *v.AgeMs, v.Temperature})
		if err != nil {
			return nil, err
		}
		return map[string]bool{"accepted": accepted}, nil
	}, RoleDevice))
	mux.HandleFunc("POST /api/devices/source", action(a, func(r *http.Request, _ string, v struct {
		DeviceID string `json:"deviceId"`
		Source   Source `json:"source"`
	}) (any, error) {
		key, err := a.SetSource(sessionToken(r), v.DeviceID, v.Source)
		if err != nil || key == "" {
			return nil, err
		}
		return map[string]string{"key": key}, nil // この応答でだけ渡す
	}, RoleAdmin))
	mux.HandleFunc("POST /api/devices/threshold", action(a, func(_ *http.Request, name string, v struct {
		DeviceID    string  `json:"deviceId"`
		WarningTemp float64 `json:"warningTemp"`
	}) (any, error) {
		return nil, m.SetThreshold(v.DeviceID, v.WarningTemp, name)
	}, RoleAdmin))
}
