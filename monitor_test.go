package main

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
)

const t0 = int64(1_800_000_000_000)

type fakeClock struct{ ms atomic.Int64 }

func (c *fakeClock) now() int64 { return c.ms.Load() }

type memStore struct{ err error }

func (s *memStore) Append(Entry) error       { return s.err }
func (s *memStore) Compact(*persisted) error { return nil }

func ptr(v float64) *float64 { return &v }

func newTestMonitor() (*Monitor, *fakeClock, *memStore) {
	c, s := &fakeClock{}, &memStore{}
	c.ms.Store(t0)
	return newMonitor(defaultState(), s, c.now), c, s
}

// advance は実際の動作と同じように、500ms以下の刻みで Tick しながら時刻を進める。
func advance(m *Monitor, c *fakeClock, ms int64) {
	for ms > 0 {
		step := min(ms, 500)
		c.ms.Add(step)
		m.Tick()
		ms -= step
	}
}

func mustReceive(t *testing.T, m *Monitor, temp *float64) {
	t.Helper()
	if err := m.Receive("D-01", temp); err != nil {
		t.Fatal(err)
	}
}

func wantState(t *testing.T, m *Monitor, want State) {
	t.Helper()
	if got := m.p.find("D-01").State; got != want {
		t.Fatalf("state = %s, want %s", got, want)
	}
	// 正常な動作で到達する状態は、再起動時の検証で必ず受け入れられなければならない
	if err := m.p.validate(); err != nil {
		t.Fatalf("到達した状態が検証で拒否された: %v", err)
	}
}

func TestTemperatureBoundaries(t *testing.T) {
	for _, tc := range []struct {
		temp float64
		want State
		err  error
	}{
		{-50.1, StateWaiting, errBadTemp},
		{-50, StateNormal, nil},
		{69.9, StateNormal, nil},
		{math.Nextafter(70, 0), StateNormal, nil},
		{70, StateWarning, nil},
		{150, StateWarning, nil},
		{150.1, StateWaiting, errBadTemp},
		{math.NaN(), StateWaiting, errBadTemp},
		{math.Inf(1), StateWaiting, errBadTemp},
	} {
		m, _, _ := newTestMonitor()
		if err := m.Receive("D-01", &tc.temp); !errors.Is(err, tc.err) {
			t.Errorf("%v: err = %v, want %v", tc.temp, err, tc.err)
		}
		if got := m.p.find("D-01").State; got != tc.want {
			t.Errorf("%v: state = %s, want %s", tc.temp, got, tc.want)
		}
	}
}

func TestSilenceBoundariesAndRecovery(t *testing.T) {
	m, c, _ := newTestMonitor()
	mustReceive(t, m, ptr(40))
	advance(m, c, missingAfterMs-1)
	wantState(t, m, StateNormal)
	advance(m, c, 1)
	wantState(t, m, StateMissing)
	advance(m, c, offlineAfterMs-missingAfterMs-1)
	wantState(t, m, StateMissing)
	advance(m, c, 1)
	wantState(t, m, StateOffline)
	advance(m, c, 60_000)
	mustReceive(t, m, ptr(41))
	wantState(t, m, StateNormal)

	var got []State
	for _, e := range m.p.Events {
		got = append(got, e.To)
	}
	if want := []State{StateNormal, StateOffline, StateMissing, StateNormal}; !reflect.DeepEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	rec := m.p.Events[0]
	if want := int64(offlineAfterMs - missingAfterMs + 60_000); rec.Kind != KindRecovered || rec.DurationMs != want {
		t.Fatalf("recovery = %+v, want duration %d", rec, want)
	}
	if first := m.p.Events[3]; first.Kind != KindStarted {
		t.Fatalf("first event = %+v", first)
	}
}

func TestRecoverIntoWarningKeepsFaultOpen(t *testing.T) {
	m, c, _ := newTestMonitor()
	mustReceive(t, m, ptr(40))
	advance(m, c, offlineAfterMs)
	since := m.p.find("D-01").FaultSince
	mustReceive(t, m, ptr(80))
	wantState(t, m, StateWarning)
	if d := m.p.find("D-01"); d.FaultSince != since || m.p.Events[0].Kind != KindFault {
		t.Fatalf("fault should continue: %+v", d)
	}
	advance(m, c, 2_000)
	mustReceive(t, m, ptr(40))
	if e := m.p.Events[0]; e.Kind != KindRecovered || e.DurationMs != c.now()-since {
		t.Fatalf("recovery = %+v", e)
	}
}

func TestHeartbeat(t *testing.T) {
	m, c, _ := newTestMonitor()
	mustReceive(t, m, nil)
	wantState(t, m, StateWaiting) // 温度を受信するまでは初回待ち
	if m.p.find("D-01").LastSeen != t0 || len(m.p.Events) != 0 {
		t.Fatal("heartbeat should only update lastSeen")
	}
	mustReceive(t, m, ptr(75))
	for range 10 {
		advance(m, c, 4_000)
		mustReceive(t, m, nil)
	}
	wantState(t, m, StateWarning) // 温度が届かなくても通信は継続している
	advance(m, c, offlineAfterMs)
	wantState(t, m, StateOffline)
	if err := m.Receive("D-99", nil); !errors.Is(err, errUnknownDevice) {
		t.Fatalf("err = %v", err)
	}
}

func TestFirstReadingInWarningRange(t *testing.T) {
	m, c, _ := newTestMonitor()
	mustReceive(t, m, ptr(90))
	if e := m.p.Events[0]; e.Kind != KindStarted || e.To != StateWarning {
		t.Fatalf("event = %+v", e)
	}
	c.ms.Add(3_000)
	mustReceive(t, m, ptr(40))
	if e := m.p.Events[0]; e.Kind != KindRecovered || e.DurationMs != 3_000 {
		t.Fatalf("event = %+v", e)
	}
}

// 初回待ちは障害ではなく、時間がたっても途絶やオフラインにならない。
func TestNeverSeenDeviceStaysWaiting(t *testing.T) {
	m, c, _ := newTestMonitor()
	advance(m, c, 60_000)
	wantState(t, m, StateWaiting)
	if len(m.p.Events) != 0 {
		t.Fatalf("events = %v", m.p.Events)
	}
}

// 温度が未着でも、ハートビートが途絶えれば障害とし、再開すれば初回待ちに復旧する。
func TestOutageBeforeFirstTemperature(t *testing.T) {
	m, c, _ := newTestMonitor()
	mustReceive(t, m, nil)
	advance(m, c, missingAfterMs)
	wantState(t, m, StateMissing)
	if e := m.p.Events[0]; e.Kind != KindFault || e.From != StateWaiting {
		t.Fatalf("event = %+v", e)
	}
	advance(m, c, offlineAfterMs-missingAfterMs)
	wantState(t, m, StateOffline)
	mustReceive(t, m, nil)
	wantState(t, m, StateWaiting)
	if e := m.p.Events[0]; e.Kind != KindRecovered || e.DurationMs != offlineAfterMs-missingAfterMs {
		t.Fatalf("event = %+v", e)
	}
	mustReceive(t, m, ptr(40))
	wantState(t, m, StateNormal)
	if e := m.p.Events[0]; e.Kind != KindStarted {
		t.Fatalf("event = %+v", e)
	}
}

func TestClockJumpIsNotAnOutage(t *testing.T) {
	for name, jump := range map[string]int64{"スリープ復帰": 3_600_000, "時計の逆行": -3_600_000} {
		t.Run(name, func(t *testing.T) {
			m, c, _ := newTestMonitor()
			mustReceive(t, m, ptr(40))
			c.ms.Add(jump)
			m.Tick()
			wantState(t, m, StateNormal)
			advance(m, c, missingAfterMs-1)
			wantState(t, m, StateNormal)
			advance(m, c, 1)
			wantState(t, m, StateMissing)
		})
	}
	m, c, _ := newTestMonitor()
	mustReceive(t, m, ptr(40))
	c.ms.Add(-10) // 小さな逆行では時刻を戻さない
	mustReceive(t, m, ptr(41))
	if at := m.p.find("D-01").LastSeen; at != t0 {
		t.Fatalf("lastSeen = %d", at)
	}
}

func TestStoreFailureKeepsStateAndRetries(t *testing.T) {
	m, c, s := newTestMonitor()
	mustReceive(t, m, ptr(40))
	s.err = errors.New("disk full")
	if err := m.Receive("D-01", ptr(90)); !errors.Is(err, errStore) {
		t.Fatalf("err = %v", err)
	}
	if err := m.SetMode("D-01", ModeDown); !errors.Is(err, errStore) {
		t.Fatalf("err = %v", err)
	}
	advance(m, c, missingAfterMs)
	wantState(t, m, StateNormal)
	if d := m.p.find("D-01"); d.Mode != ModeNormal || len(d.History) != 1 {
		t.Fatalf("unsaved change was applied: %+v", d)
	}
	s.err = nil
	advance(m, c, 500)
	wantState(t, m, StateMissing)
	if at := m.p.Events[0].At; at != t0+missingAfterMs {
		t.Fatalf("event at %d", at)
	}
}

func TestLimitsOnRetainedData(t *testing.T) {
	m, c, _ := newTestMonitor()
	for i := range maxEvents + 50 {
		c.ms.Add(1_000)
		mustReceive(t, m, ptr(float64(40+(i%2)*40)))
	}
	if d := m.p.find("D-01"); len(d.History) != maxHistory || d.History[maxHistory-1].At != c.now() {
		t.Fatalf("history = %d", len(d.History))
	}
	if len(m.p.Events) != maxEvents || m.p.Events[0].ID != maxEvents+50 {
		t.Fatalf("events = %d, newest %d", len(m.p.Events), m.p.Events[0].ID)
	}
}

// 並行した書き込みの後も、保存内容から同じ状態を復元できることを確認する。
func TestConcurrentUse(t *testing.T) {
	dir := t.TempDir()
	store, p, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Prepare(); err != nil {
		t.Fatal(errors.Join(err, store.Close()))
	}
	store.limit = 100 // 並行処理の途中でスナップショット化も起こす
	m := newMonitor(p, store, wallClock)
	const workers, each = 8, 60
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			ch, cancel := m.Subscribe()
			defer cancel()
			for i := range each {
				id := p.Devices[(w+i)%6].ID
				if err := m.Receive(id, ptr(float64(60+i%20))); err != nil {
					t.Error(err)
				}
				if err := m.SetMode("D-01", []Mode{ModeNormal, ModeHot, ModeDown}[(w+i)%3]); err != nil {
					t.Error(err)
				}
				m.Tick()
				if _, err := m.SnapshotJSON(); err != nil {
					t.Error(err)
				}
				select {
				case <-ch:
				default:
				}
			}
		})
	}
	wg.Wait()
	if len(m.subs) != 0 {
		t.Errorf("subscribers = %d", len(m.subs))
	}
	total := 0
	for _, d := range p.Devices {
		total += len(d.History)
	}
	if total != workers*each {
		t.Errorf("readings = %d, want %d", total, workers*each)
	}
	for i := 1; i < len(p.Events); i++ {
		if p.Events[i-1].ID != p.Events[i].ID+1 {
			t.Fatalf("event IDs are not consecutive at %d", i)
		}
	}
	want, _ := json.Marshal(p)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, p2, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, _ := json.Marshal(p2); string(got) != string(want) {
		t.Errorf("restored state differs\n got %s\nwant %s", got, want)
	}
}
