package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

// 2025-01-01T00:00:00Z。各テストの時刻は、ここからの相対値（ミリ秒）で表す。
const regressionStart int64 = 1735689600000

// monitorRig は、時計をテスト側で固定した Monitor。
type monitorRig struct {
	p  *persisted
	m  *Monitor
	at int64
}

func newMonitorRig() *monitorRig {
	r := &monitorRig{p: normalDevices(), at: regressionStart}
	r.m = newMonitor(r.p, discardReadings{}, func() int64 { return r.at })
	return r
}

func (r *monitorRig) receive(t *testing.T, offset int64, id string, temp float64) {
	t.Helper()
	r.at = regressionStart + offset
	if err := r.m.Receive(id, &temp); err != nil {
		t.Fatalf("receive %s at +%d: %v", id, offset, err)
	}
}

func (r *monitorRig) tick(offset int64) {
	r.at = regressionStart + offset
	r.m.Tick()
}

// check は D-01 の状態と障害開始時刻、履歴の件数を確認する。faultSince の 0 は障害なし。
func (r *monitorRig) check(t *testing.T, state State, faultSince int64, events int) {
	t.Helper()
	d := r.p.find("D-01")
	if d == nil {
		t.Fatal("missing device D-01")
	}
	if d.State != state || d.FaultSince != faultSince || len(r.p.Events) != events {
		t.Fatalf("at +%d: got state %s, faultSince %d, %d events; want %s, %d, %d",
			r.at-regressionStart, d.State, d.FaultSince, len(r.p.Events), state, faultSince, events)
	}
}

func regressionTemp(v float64) *float64 { return &v }

// checkRegressionList は、温度のポインターの先も含めて比較する。nil と空は区別しない。
func checkRegressionList[T any](t *testing.T, name string, got, want []T) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		g, _ := json.Marshal(got)
		w, _ := json.Marshal(want)
		t.Fatalf("%s:\n got %s\nwant %s", name, g, w)
	}
}

// regressionSeries は i=first..last の測定（+i秒、20+i/10℃）を返す。
func regressionSeries(first, last int) []Reading {
	var rs []Reading
	for i := first; i <= last; i++ {
		rs = append(rs, Reading{At: regressionStart + int64(i)*1000, Temperature: float64(200+i) / 10})
	}
	return rs
}

func TestThresholdRegression(t *testing.T) {
	for _, tc := range []struct {
		name       string
		temp       float64
		state      State
		faultSince int64
		notices    []Notice
	}{
		{"T01_below", 69.9, "normal", 0, nil},
		{"T02_equal", 70.0, "warning", 1735689600000, []Notice{
			{ID: 1, DeviceID: "D-01", Kind: "warning", At: 1735689600000, Temperature: regressionTemp(70.0)},
		}},
		{"T03_above", 70.1, "warning", 1735689600000, []Notice{
			{ID: 1, DeviceID: "D-01", Kind: "warning", At: 1735689600000, Temperature: regressionTemp(70.1)},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMonitorRig()
			r.receive(t, 0, "D-01", tc.temp)
			r.check(t, tc.state, tc.faultSince, 1)
			checkRegressionList(t, "history", r.p.find("D-01").History, []Reading{
				{At: 1735689600000, Temperature: tc.temp},
			})
			checkRegressionList(t, "events", r.p.Events, []Event{
				{ID: 1, DeviceID: "D-01", Kind: "started", From: "waiting", To: tc.state, At: 1735689600000, Temperature: &tc.temp},
			})
			checkRegressionList(t, "notices", r.p.Notices, tc.notices)
		})
	}
}

func TestS01NormalToWarning(t *testing.T) {
	r := newMonitorRig()
	r.receive(t, 0, "D-01", 25)
	r.check(t, "normal", 0, 1)
	r.receive(t, 1000, "D-01", 72)
	r.check(t, "warning", regressionStart+1000, 2)
	checkRegressionList(t, "events", r.p.Events, []Event{
		{ID: 2, DeviceID: "D-01", Kind: "fault", From: "normal", To: "warning", At: regressionStart + 1000, Temperature: regressionTemp(72)},
		{ID: 1, DeviceID: "D-01", Kind: "started", From: "waiting", To: "normal", At: regressionStart, Temperature: regressionTemp(25)},
	})
}

func TestS02MissingBoundary(t *testing.T) {
	r := newMonitorRig()
	r.receive(t, 0, "D-01", 25)
	r.tick(3000)
	r.check(t, "normal", 0, 1)
	r.tick(5999)
	r.check(t, "normal", 0, 1)
	r.tick(6000)
	r.check(t, "missing", regressionStart+6000, 2)
	checkRegressionList(t, "events", r.p.Events, []Event{
		{ID: 2, DeviceID: "D-01", Kind: "fault", From: "normal", To: "missing", At: regressionStart + 6000, Temperature: regressionTemp(25)},
		{ID: 1, DeviceID: "D-01", Kind: "started", From: "waiting", To: "normal", At: regressionStart, Temperature: regressionTemp(25)},
	})
}

func TestS03OfflineBoundary(t *testing.T) {
	r := newMonitorRig()
	r.receive(t, 0, "D-01", 25)
	r.tick(3000)
	r.check(t, "normal", 0, 1)
	// 時計の飛びと判定されない間隔で進める。
	for _, offset := range []int64{6000, 10000, 14999} {
		r.tick(offset)
		r.check(t, "missing", regressionStart+6000, 2)
	}
	for _, offset := range []int64{15000, 15001} {
		r.tick(offset)
		r.check(t, "offline", regressionStart+6000, 3)
	}
	checkRegressionList(t, "events", r.p.Events, []Event{
		{ID: 3, DeviceID: "D-01", Kind: "fault", From: "missing", To: "offline", At: regressionStart + 15000, Temperature: regressionTemp(25)},
		{ID: 2, DeviceID: "D-01", Kind: "fault", From: "normal", To: "missing", At: regressionStart + 6000, Temperature: regressionTemp(25)},
		{ID: 1, DeviceID: "D-01", Kind: "started", From: "waiting", To: "normal", At: regressionStart, Temperature: regressionTemp(25)},
	})
}

func TestS04RecoverFromMissing(t *testing.T) {
	r := newMonitorRig()
	r.receive(t, 0, "D-01", 25)
	r.tick(3000)
	r.tick(6000)
	r.check(t, "missing", regressionStart+6000, 2)
	r.receive(t, 8000, "D-01", 26)
	r.check(t, "normal", 0, 3)
	checkRegressionList(t, "events", r.p.Events, []Event{
		{ID: 3, DeviceID: "D-01", Kind: "recovered", From: "missing", To: "normal", At: regressionStart + 8000, Temperature: regressionTemp(26), DurationMs: 2000},
		{ID: 2, DeviceID: "D-01", Kind: "fault", From: "normal", To: "missing", At: regressionStart + 6000, Temperature: regressionTemp(25)},
		{ID: 1, DeviceID: "D-01", Kind: "started", From: "waiting", To: "normal", At: regressionStart, Temperature: regressionTemp(25)},
	})
}

func TestS05RecoverFromOffline(t *testing.T) {
	r := newMonitorRig()
	r.receive(t, 0, "D-01", 25)
	r.tick(3000)
	r.tick(6000)
	r.check(t, "missing", regressionStart+6000, 2)
	r.tick(10000)
	r.tick(15000)
	r.check(t, "offline", regressionStart+6000, 3)
	r.receive(t, 16000, "D-01", 26)
	r.check(t, "normal", 0, 4)
	// 継続時間は、オフラインになった時刻ではなく途絶の開始から数える。
	checkRegressionList(t, "events", r.p.Events, []Event{
		{ID: 4, DeviceID: "D-01", Kind: "recovered", From: "offline", To: "normal", At: regressionStart + 16000, Temperature: regressionTemp(26), DurationMs: 10000},
		{ID: 3, DeviceID: "D-01", Kind: "fault", From: "missing", To: "offline", At: regressionStart + 15000, Temperature: regressionTemp(25)},
		{ID: 2, DeviceID: "D-01", Kind: "fault", From: "normal", To: "missing", At: regressionStart + 6000, Temperature: regressionTemp(25)},
		{ID: 1, DeviceID: "D-01", Kind: "started", From: "waiting", To: "normal", At: regressionStart, Temperature: regressionTemp(25)},
	})
}

func TestHistoryRegression(t *testing.T) {
	for _, tc := range []struct {
		name        string
		last        int // 投入する最後の i
		wantFirst   int // 残る最初の i
		head, tail  Reading
		otherDevice bool // D-02 にも1件投入する
	}{
		{"H01_90_readings", 89, 0,
			Reading{At: 1735689600000, Temperature: 20.0}, Reading{At: 1735689689000, Temperature: 28.9}, false},
		{"H02_91_readings", 90, 1,
			Reading{At: 1735689601000, Temperature: 20.1}, Reading{At: 1735689690000, Temperature: 29.0}, false},
		{"H03_per_device", 94, 5,
			Reading{At: 1735689605000, Temperature: 20.5}, Reading{At: 1735689694000, Temperature: 29.4}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMonitorRig()
			if tc.otherDevice {
				r.receive(t, 0, "D-02", 31)
			}
			for _, s := range regressionSeries(0, tc.last) {
				r.receive(t, s.At-regressionStart, "D-01", s.Temperature)
			}
			checkNormalHistory(t, r.p, "D-01", regressionSeries(tc.wantFirst, tc.last))
			h := r.p.find("D-01").History
			if len(h) != 90 || h[0] != tc.head || h[len(h)-1] != tc.tail {
				t.Fatalf("got %d readings from %v to %v, want 90 from %v to %v",
					len(h), h[0], h[len(h)-1], tc.head, tc.tail)
			}
			if tc.otherDevice {
				checkNormalHistory(t, r.p, "D-02", []Reading{{At: 1735689600000, Temperature: 31}})
			}
		})
	}
}

// receiveWarningAndRecovery は N01 の入力。警告と復旧の通知が1件ずつできる。
func receiveWarningAndRecovery(t *testing.T) *monitorRig {
	t.Helper()
	r := newMonitorRig()
	r.receive(t, 0, "D-01", 75)
	r.receive(t, 1000, "D-01", 76)
	if len(r.p.Notices) != 1 {
		t.Fatalf("notices while warning continues: got %d, want 1", len(r.p.Notices))
	}
	r.receive(t, 2000, "D-01", 25)
	return r
}

func TestN01WarningAndRecoveryNotices(t *testing.T) {
	r := receiveWarningAndRecovery(t)
	checkRegressionList(t, "notices", r.p.Notices, []Notice{
		{ID: 2, DeviceID: "D-01", Kind: "recovered", At: regressionStart + 2000, Temperature: regressionTemp(25)},
		{ID: 1, DeviceID: "D-01", Kind: "warning", At: regressionStart, Temperature: regressionTemp(75)},
	})
}

func TestN02NoticeCooldown(t *testing.T) {
	r := newMonitorRig()
	checkCount := func(want int) {
		t.Helper()
		if got := len(r.p.Notices); got != want {
			t.Fatalf("notices at +%d: got %d, want %d", r.at-regressionStart, got, want)
		}
	}
	r.receive(t, 0, "D-01", 75)
	checkCount(1)
	r.receive(t, 1000, "D-01", 25)
	checkCount(2)
	for offset := int64(2000); offset <= 59000; offset += 1000 {
		r.receive(t, offset, "D-01", 75)
		checkCount(2)
	}
	r.tick(59999)
	checkCount(2)
	r.tick(60000)
	checkCount(3)
	r.tick(60001)
	checkRegressionList(t, "notices", r.p.Notices, []Notice{
		{ID: 3, DeviceID: "D-01", Kind: "warning", At: regressionStart + 60000, Temperature: regressionTemp(75)},
		{ID: 2, DeviceID: "D-01", Kind: "recovered", At: regressionStart + 1000, Temperature: regressionTemp(25)},
		{ID: 1, DeviceID: "D-01", Kind: "warning", At: regressionStart, Temperature: regressionTemp(75)},
	})
}

func TestN03ReadStatePerUser(t *testing.T) {
	r := receiveWarningAndRecovery(t)
	for _, through := range []int64{2, 1, 2} {
		if err := r.m.MarkRead("user-a", through); err != nil {
			t.Fatalf("mark read through %d: %v", through, err)
		}
		if a, b := r.p.Reads["user-a"], r.p.Reads["user-b"]; a != 2 || b != 0 {
			t.Fatalf("after through %d: got A=%d B=%d, want A=2 B=0", through, a, b)
		}
		if len(r.p.Notices) != 2 {
			t.Fatalf("notices: got %d, want 2", len(r.p.Notices))
		}
	}
}
