package main

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// State は機器の現在の状態。
type State string

const (
	StateNormal  State = "normal"  // 正常
	StateWarning State = "warning" // 警告（温度がしきい値以上）
	StateWaiting State = "waiting" // 未受信（初回待ち）：温度をまだ一度も受信していない。障害ではない
	StateMissing State = "missing" // 未受信（途絶）：受信していた機器からの受信が途絶えた。障害の第1段階
	StateOffline State = "offline" // オフライン：途絶が続き、通信断と判定した。障害の第2段階
)

// isFault は、障害として継続時間を数える状態かどうかを返す。
func (s State) isFault() bool { return s != StateNormal && s != StateWaiting }

// Mode は架空機器シミュレーターの動作モード。
type Mode string

const (
	ModeNormal Mode = "normal" // 通常運転
	ModeHot    Mode = "hot"    // 高温を送信
	ModeDown   Mode = "down"   // 通信断（何も送信しない）
)

const (
	warningTemp = 70.0  // この値以上で警告（既定値。機器ごとに変更できる）
	minTemp     = -50.0 // 受け付ける温度の下限（この値を含む）
	maxTemp     = 150.0 // 受け付ける温度の上限（この値を含む）

	// 途絶は2段階で判定する（提案仕様。README「途絶の2段階判定」を参照）。
	missingAfterMs = 6_000  // 最終受信からこの時間以上で未受信（途絶）
	offlineAfterMs = 15_000 // 最終受信からこの時間以上でオフライン

	// 監視処理自体がこの時間を超えて止まった場合（PCのスリープなど）や時計が
	// 大きく動いた場合は、機器の障害とみなさず、その時点から経過時間を数え直す。
	clockJumpMs = 5_000

	maxHistory = 90  // 機器ごとに保持する温度の件数
	maxEvents  = 200 // 保持する障害履歴の件数
)

var (
	errUnknownDevice = errors.New("登録されていない機器IDです")
	errBadTemp       = fmt.Errorf("temperature は %g〜%g の数値で指定してください", minTemp, maxTemp)
	errBadMode       = errors.New("mode は normal / hot / down のいずれかを指定してください")
	errStore         = errors.New("データを保存できませんでした")
)

// Reading は受信した温度。At は測定した時刻で、受信が遅れた場合は受信時刻より前になる。
type Reading struct {
	Temperature float64 `json:"temperature"`
	At          int64   `json:"at"`
}

// EventKind は履歴の種別。
type EventKind string

const (
	KindStarted   EventKind = "started"   // 初回受信（警告域の場合もある）
	KindFault     EventKind = "fault"     // 障害の発生・変化
	KindRecovered EventKind = "recovered" // 障害からの復旧
)

// Event は状態遷移の記録。
type Event struct {
	ID          int64     `json:"id"`
	DeviceID    string    `json:"deviceId"`
	Kind        EventKind `json:"kind"`
	From        State     `json:"from"`
	To          State     `json:"to"`
	At          int64     `json:"at"`
	Temperature *float64  `json:"temperature,omitempty"`
	// DurationMs は復旧時のみ設定する。障害の発生から復旧までの時間。
	DurationMs int64 `json:"durationMs,omitempty"`
	// WarningTemp は判定に使った警告のしきい値。0 は既定値
	WarningTemp float64 `json:"warningTemp,omitempty"`
}

// Device は機器の状態。永続化とAPI応答の両方で使う。
type Device struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Location   string    `json:"location"`
	Mode       Mode      `json:"mode"`
	State      State     `json:"state"`
	StateSince int64     `json:"stateSince"` // 0 は状態遷移なし（初回待ちのまま）
	FaultSince int64     `json:"faultSince"` // 0 は障害なし
	LastSeen   int64     `json:"lastSeen"`   // 届いたうちで最も新しい測定（ハートビートを含む）の時刻。0 は受信なし
	History    []Reading `json:"history"`
	// Notified は最後に通知した内容。空なら、まだ何も通知していない
	Notified    NoticeKind `json:"notified,omitempty"`
	WarningTemp float64    `json:"warningTemp,omitempty"` // 警告のしきい値。0 は既定値
	Link        Link       `json:"link,omitzero"`
}

func (d *Device) temperature() *float64 {
	if len(d.History) == 0 {
		return nil
	}
	t := d.History[len(d.History)-1].Temperature
	return &t
}

func (d *Device) limit() float64 { return cmp.Or(d.WarningTemp, warningTemp) }

// persisted は保存対象の全状態。スナップショットファイルの中身でもある。
type persisted struct {
	Seq      int64     `json:"seq"`     // 反映済みジャーナルの通し番号
	EventID  int64     `json:"eventId"` // 最後に採番した履歴ID
	Devices  []*Device `json:"devices"`
	Events   []Event   `json:"events"`   // 新しい順
	NoticeID int64     `json:"noticeId"` // 最後に採番した通知ID
	Notices  []Notice  `json:"notices"`  // 新しい順
	AuditID  int64     `json:"auditId"`  // 最後に採番した操作の記録ID
	AuthSeq  int64     `json:"authSeq"`  // 記録済みの Audit.Seq の最大値
	Audits   []Audit   `json:"audits"`   // 新しい順
	// Reads は利用者ごとの、既読にした最後の通知ID
	Reads map[string]int64 `json:"reads"`
}

// Entry はジャーナルの1行。1回の操作による変更をすべて含み、行単位で反映する。
// 機器に関係しない変更（利用者の操作の記録、通知の既読）では、DeviceID は空になる。
type Entry struct {
	Seq         int64    `json:"seq"`
	DeviceID    string   `json:"deviceId,omitempty"`
	SeenAt      int64    `json:"seenAt,omitempty"`      // 受信時刻（ハートビート・温度）
	Temperature *float64 `json:"temperature,omitempty"` // 温度を受信した場合のみ
	Mode        Mode     `json:"mode,omitempty"`        // モード変更の場合のみ
	WarningTemp float64  `json:"warningTemp,omitempty"` // しきい値の変更の場合のみ
	Link        *Link    `json:"link,omitempty"`        // 番号付きの受信と、接続の開始の場合のみ
	Events      []Event  `json:"events,omitempty"`
	Notice      *Notice  `json:"notice,omitempty"`
	Audit       *Audit   `json:"audit,omitempty"`
	Read        *Read    `json:"read,omitempty"`
}

func defaultState() *persisted {
	p := &persisted{Events: []Event{}, Notices: []Notice{}, Audits: []Audit{}, Reads: map[string]int64{}}
	for i, v := range [][2]string{
		{"搬送モーター", "第1ライン"},
		{"冷却ポンプ", "機械室"},
		{"制御盤", "第1ライン"},
		{"排気ファン", "屋上"},
		{"乾燥ユニット", "第2ライン"},
		{"循環ポンプ", "機械室"},
	} {
		p.Devices = append(p.Devices, &Device{
			ID: fmt.Sprintf("D-%02d", i+1), Name: v[0], Location: v[1],
			Mode: ModeNormal, State: StateWaiting, History: []Reading{},
		})
	}
	p.Devices[1].Mode = ModeHot // 初回起動時から警告の例を表示する
	return p
}

func (p *persisted) find(id string) *Device {
	for _, d := range p.Devices {
		if d.ID == id {
			return d
		}
	}
	return nil
}

// apply は記録済みの変更を反映する。通常動作と再起動時の復元で同じ処理を使う。
func (p *persisted) apply(e Entry) error {
	d := p.find(e.DeviceID)
	if d == nil && (e.DeviceID != "" || e.changesDevice()) {
		return fmt.Errorf("%w: %q", errUnknownDevice, e.DeviceID)
	}
	if a := e.Audit; a != nil {
		if a.ID != p.AuditID+1 || (a.Seq != 0 && a.Seq <= p.AuthSeq) {
			return fmt.Errorf("操作の記録の番号（%d, %d）が連続していません", a.ID, a.Seq)
		}
		p.addAudit(*a)
	}
	if r := e.Read; r != nil {
		if r.Through > p.NoticeID {
			return fmt.Errorf("既読の通知ID（%d）が最新の通知ID（%d）を超えています", r.Through, p.NoticeID)
		}
		p.Reads[r.User] = r.Through
	}
	if e.Mode != "" {
		d.Mode = e.Mode
	}
	if e.WarningTemp != 0 {
		d.WarningTemp = e.WarningTemp
	}
	if l := e.Link; l != nil {
		if !l.follows(d.Link) {
			return fmt.Errorf("機器 %s の受信番号（%+v）が、前の番号（%+v）に続いていません", d.ID, *l, d.Link)
		}
		d.Link = *l
	}
	if e.SeenAt != 0 {
		d.LastSeen = e.SeenAt
		if e.Temperature != nil {
			d.History = append(d.History, Reading{*e.Temperature, e.SeenAt})
			if n := len(d.History) - maxHistory; n > 0 {
				d.History = append([]Reading{}, d.History[n:]...)
			}
		}
	}
	for _, ev := range e.Events {
		d.State, d.StateSince = ev.To, ev.At
		if !ev.To.isFault() {
			d.FaultSince = 0
		} else if d.FaultSince == 0 {
			d.FaultSince = ev.At
		}
		p.EventID = ev.ID
		p.Events = append([]Event{ev}, p.Events...)
		if len(p.Events) > maxEvents {
			p.Events = p.Events[:maxEvents]
		}
	}
	if n := e.Notice; n != nil {
		d.Notified, p.NoticeID = n.Kind, n.ID
		p.Notices = append([]Notice{*n}, p.Notices...)
		if len(p.Notices) > maxNotices {
			p.Notices = p.Notices[:maxNotices]
		}
	}
	p.Seq = e.Seq
	return nil
}

// changesDevice は、機器の状態に関する変更を含むかどうかを返す。
func (e Entry) changesDevice() bool {
	return e.SeenAt != 0 || e.Mode != "" || e.WarningTemp != 0 || e.Link != nil || len(e.Events) > 0 || e.Notice != nil
}

// journal は変更の保存先。
type journal interface {
	Append(Entry) error
	Compact(*persisted) error
}

// Monitor は全機器の状態を管理する。公開メソッドは並行して呼び出せる。
type Monitor struct {
	mu        sync.Mutex
	p         *persisted
	store     journal
	clock     func() int64
	startedAt int64
	graceFrom int64 // 途絶時間の起点の下限（起動時刻、または時計の飛びを検知した時刻）
	lastNow   int64
	subs      map[chan struct{}]struct{}
	// common は全状態のうち全利用者で同じ部分のJSON。nil なら次に必要とした接続が作る。
	// 作った後は書き換えず、commit で捨てるだけにする（使っている接続がなくなればGCが回収する）
	common []byte
}

func newMonitor(p *persisted, store journal, clock func() int64) *Monitor {
	now := clock()
	return &Monitor{
		p: p, store: store, clock: clock,
		startedAt: now, graceFrom: now, lastNow: now,
		subs: map[chan struct{}]struct{}{},
	}
}

func wallClock() int64 { return time.Now().UnixMilli() }

// now は判定に使う時刻を返す。小さな逆行は前回値に丸め、大きな飛びは数え直しの起点にする。
func (m *Monitor) now() int64 {
	t := m.clock()
	switch delta := t - m.lastNow; {
	case delta > clockJumpMs || delta < -clockJumpMs:
		m.graceFrom = t
	case delta < 0:
		return m.lastNow
	}
	m.lastNow = t
	return t
}

// silenceFrom は、機器からの受信が途絶えたと判断できる起点の時刻を返す。
func (m *Monitor) silenceFrom(d *Device, now int64) int64 {
	if d.LastSeen < m.graceFrom || d.LastSeen > now {
		return m.graceFrom
	}
	return d.LastSeen
}

type transition struct {
	to State
	at int64
}

// overdue は時間の経過による状態の悪化を返す。回復は実際の受信だけで起こる。
func (m *Monitor) overdue(d *Device, now int64) []transition {
	if d.LastSeen == 0 || d.State == StateOffline {
		return nil
	}
	from := m.silenceFrom(d, now)
	var ts []transition
	if d.State != StateMissing && now-from >= missingAfterMs {
		ts = append(ts, transition{StateMissing, from + missingAfterMs})
	}
	if now-from >= offlineAfterMs {
		ts = append(ts, transition{StateOffline, from + offlineAfterMs})
	}
	return ts
}

// received は、受信が続いている機器の状態を、最新の温度と警告のしきい値 limit（0 は既定値）で判定する。
func received(temp *float64, limit float64) State {
	switch {
	case temp == nil:
		return StateWaiting // 通信はあるが、温度をまだ一度も受信していない
	case *temp >= cmp.Or(limit, warningTemp):
		return StateWarning
	default:
		return StateNormal
	}
}

func (m *Monitor) buildEvents(d *Device, temp *float64, ts []transition) []Event {
	var evs []Event
	state, fault, id := d.State, d.FaultSince, m.p.EventID
	for _, t := range ts {
		if t.to == state {
			continue
		}
		id++
		ev := Event{ID: id, DeviceID: d.ID, Kind: KindFault, From: state, To: t.to, At: t.at, Temperature: temp, WarningTemp: d.WarningTemp}
		switch {
		case state == StateWaiting && (t.to == StateNormal || t.to == StateWarning):
			ev.Kind = KindStarted
		case !t.to.isFault():
			ev.Kind = KindRecovered
			ev.DurationMs = max(0, t.at-fault)
		}
		if !t.to.isFault() {
			fault = 0
		} else if fault == 0 {
			fault = t.at
		}
		state = t.to
		evs = append(evs, ev)
	}
	return evs
}

// commit は保存に成功した変更だけをメモリに反映する。
func (m *Monitor) commit(e Entry) error {
	e.Seq = m.p.Seq + 1
	if err := m.store.Append(e); err != nil {
		log.Printf("保存に失敗しました: %v", err)
		return errStore
	}
	// apply は途中まで変更してから失敗することがあるため、成否によらず反映の前に捨てる
	m.common = nil
	if err := m.p.apply(e); err != nil {
		return err
	}
	if err := m.store.Compact(m.p); err != nil {
		// ジャーナルは残っているためデータは失われない。次回の書き込みで再試行する。
		log.Printf("スナップショットの作成に失敗しました: %v", err)
	}
	for ch := range m.subs {
		select {
		case ch <- struct{}{}:
		default: // 通知済み。受信側は次に最新の状態をまとめて読む
		}
	}
	return nil
}

// Receive は、番号のないハートビート（temp が nil）または温度を、いま測定したものとして受け付ける。
// 管理者がAPIから直接送る場合に使う。機器からの送信は Ingest で受け付ける。
func (m *Monitor) Receive(id string, temp *float64) error {
	_, err := m.receive(Telemetry{DeviceID: id, Temperature: temp})
	return err
}

// receive は、機器からの受信をすべて処理する。t.Session が 0 なら番号を確認しない。
// すでに反映した番号か、それより前の番号なら、何も変えずに false を返す。
func (m *Monitor) receive(t Telemetry) (accepted bool, err error) {
	if t.Temperature != nil && !validTemp(*t.Temperature) {
		return false, errBadTemp
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.p.find(t.DeviceID)
	if d == nil {
		return false, errUnknownDevice
	}
	var link *Link
	if t.Session != 0 {
		if t.Session != d.Link.Session {
			return false, errSessionEnded
		}
		if t.Seq <= d.Link.Seq {
			return false, nil
		}
		link = &Link{t.Session, t.Seq, d.Link.Missed + t.Seq - d.Link.Seq - 1}
	}
	now := m.now()
	seen := now - t.AgeMs
	if d.LastSeen <= now {
		seen = max(seen, d.LastSeen) // 番号の順を正とし、測定時刻が前後しないようにする
	}
	latest := t.Temperature
	if latest == nil {
		latest = d.temperature()
	}
	state, ts := d.State, m.overdue(d, now)
	if len(ts) > 0 {
		state = ts[len(ts)-1].to
	}
	// 途絶からの復旧は、新しい測定が届いたときだけとする。切断中にたまった古い測定は、履歴に加えるだけにする。
	if silent := state == StateMissing || state == StateOffline; !silent || now-seen < missingAfterMs {
		state = received(latest, d.WarningTemp)
		ts = append(ts, transition{state, now})
	}
	return true, m.commit(Entry{
		DeviceID: d.ID, SeenAt: seen, Temperature: t.Temperature, Link: link, Events: m.buildEvents(d, latest, ts),
		Notice: m.p.buildNotice(d, state, latest, now),
	})
}

// SetMode はシミュレーターの動作モードを変更し、操作した利用者とともに記録する。同時に変更された場合は後の要求が有効になる。
func (m *Monitor) SetMode(id string, mode Mode, actor string) error {
	if !mode.valid() {
		return errBadMode
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.p.find(id)
	if d == nil {
		return errUnknownDevice
	}
	if d.Mode == mode {
		return nil
	}
	return m.commit(Entry{DeviceID: id, Mode: mode, Audit: &Audit{
		ID: m.p.AuditID + 1, At: m.now(), Actor: actor, Action: ActSimulatorMode,
		Target: id, From: string(d.Mode), To: string(mode),
	}})
}

// Tick は受信の途絶を判定し、見送っていた通知を出す。画面の接続の有無に関係なく定期的に呼び出す。
func (m *Monitor) Tick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for _, d := range m.p.Devices {
		state, temp := d.State, d.temperature()
		events := m.buildEvents(d, temp, m.overdue(d, now))
		if len(events) > 0 {
			state = events[len(events)-1].To
		}
		if notice := m.p.buildNotice(d, state, temp, now); len(events) > 0 || notice != nil {
			// 失敗した場合は状態を変えず、次の Tick で再試行する
			_ = m.commit(Entry{DeviceID: d.ID, Events: events, Notice: notice})
		}
	}
}

// Modes は機器IDごとの動作モードを返す。
func (m *Monitor) Modes() (ids []string, modes []Mode) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.p.Devices {
		ids, modes = append(ids, d.ID), append(modes, d.Mode)
	}
	return ids, modes
}

// Subscribe は変更通知を受け取るチャネルを返す。
func (m *Monitor) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	m.mu.Lock()
	m.subs[ch] = struct{}{}
	m.mu.Unlock()
	return ch, func() {
		m.mu.Lock()
		delete(m.subs, ch)
		m.mu.Unlock()
	}
}
