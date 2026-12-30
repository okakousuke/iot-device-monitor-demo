package main

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

// 保存を伴わずに、通常の受信処理だけを使う。
type discardReadings struct{}

func (discardReadings) Append(Entry) error       { return nil }
func (discardReadings) Compact(*persisted) error { return nil }

func normalDevices() *persisted {
	p := defaultState()
	for _, d := range p.Devices {
		d.Mode = ModeNormal
	}
	return p
}

type normalSample struct {
	id   string
	at   int64
	temp float64
}

func receiveNormal(t *testing.T, p *persisted, store journal, samples ...normalSample) {
	t.Helper()
	now := samples[0].at
	m := newMonitor(p, store, func() int64 { return now })
	for _, s := range samples {
		now = s.at
		if err := m.Receive(s.id, &s.temp); err != nil {
			t.Fatalf("%s at %d: %v", s.id, s.at, err)
		}
	}
}

// N01 画面が読み取るキーで測定時刻と温度の組を確認する。
func TestNormalReadingDisplayData(t *testing.T) {
	p := normalDevices()
	receiveNormal(t, p, discardReadings{},
		normalSample{"D-01", 1735689600000, 24.5},
		normalSample{"D-01", 1735689602000, 26.0},
	)
	data, err := json.Marshal(p.find("D-01"))
	if err != nil {
		t.Fatal(err)
	}
	// ブラウザーと同様にキーの大文字・小文字を区別する。
	var card map[string]any
	if err := json.Unmarshal(data, &card); err != nil {
		t.Fatal(err)
	}
	// JSONをanyに読み込むと、時刻を含む数値はfloat64になる。
	want := []any{
		map[string]any{"at": 1735689600000.0, "temperature": 24.5},
		map[string]any{"at": 1735689602000.0, "temperature": 26.0},
	}
	if card["id"] != "D-01" || card["state"] != "normal" || card["lastSeen"] != 1735689602000.0 ||
		!reflect.DeepEqual(card["history"], want) {
		t.Fatalf("unexpected display data: %s", data)
	}
}

func checkNormalHistory(t *testing.T, p *persisted, id string, want []Reading) {
	t.Helper()
	d := p.find(id)
	if d == nil {
		t.Fatalf("missing device %s", id)
	}
	if !slices.Equal(d.History, want) {
		t.Fatalf("%s history: got %v, want %v", id, d.History, want)
	}
	last := want[len(want)-1]
	if d.State != StateNormal || d.LastSeen != last.At {
		t.Fatalf("%s: got %s at %d, want normal at %d", id, d.State, d.LastSeen, last.At)
	}
}

// N02 交互に届く測定を機器ごとに集計し、受信開始は各機器の初回だけ記録する。
func TestNormalReadingsByDevice(t *testing.T) {
	p := normalDevices()
	receiveNormal(t, p, discardReadings{},
		normalSample{"D-01", 1735689600000, 24.5},
		normalSample{"D-03", 1735689601000, 31.5},
		normalSample{"D-01", 1735689602000, 26.0},
		normalSample{"D-03", 1735689603000, 30.0},
		normalSample{"D-01", 1735689604000, 25.5},
	)
	checkNormalHistory(t, p, "D-01", []Reading{
		{At: 1735689600000, Temperature: 24.5},
		{At: 1735689602000, Temperature: 26.0},
		{At: 1735689604000, Temperature: 25.5},
	})
	checkNormalHistory(t, p, "D-03", []Reading{
		{At: 1735689601000, Temperature: 31.5},
		{At: 1735689603000, Temperature: 30.0},
	})
	if len(p.Devices) != 6 {
		t.Fatalf("device count: got %d, want 6", len(p.Devices))
	}
	for _, id := range []string{"D-02", "D-04", "D-05", "D-06"} {
		if d := p.find(id); d == nil || len(d.History) != 0 {
			t.Fatalf("%s: expected device with empty history", id)
		}
	}
	if len(p.Events) != 2 ||
		p.Events[0].Kind != KindStarted || p.Events[0].DeviceID != "D-03" || p.Events[0].At != 1735689601000 ||
		p.Events[1].Kind != KindStarted || p.Events[1].DeviceID != "D-01" || p.Events[1].At != 1735689600000 {
		t.Fatalf("unexpected start events: %+v", p.Events)
	}
}

// 関数を抜けるたびに保存先を閉じ、次の呼び出しではディスクから読み直す。
func withNormalStore(t *testing.T, dir string, use func(*Store, *persisted)) {
	t.Helper()
	s, p, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
	}()
	if err := s.Prepare(); err != nil {
		t.Fatal(err)
	}
	use(s, p)
}

// N03 新規の一時保存先を再開しても、通常の測定を続けられる。
func TestNormalReadingsReopen(t *testing.T) {
	dir := t.TempDir()
	if err := writeData(dir, normalDevices(), nil, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	withNormalStore(t, dir, func(s *Store, p *persisted) {
		receiveNormal(t, p, s,
			normalSample{"D-01", 1735689600000, 24.5},
			normalSample{"D-01", 1735689602000, 26.0},
		)
	})

	want := []Reading{
		{At: 1735689600000, Temperature: 24.5},
		{At: 1735689602000, Temperature: 26.0},
		{At: 1735689604000, Temperature: 25.5},
	}
	for _, n := range []int{2, 3} {
		withNormalStore(t, dir, func(s *Store, p *persisted) {
			checkNormalHistory(t, p, "D-01", want[:n])
			if p.Seq != int64(n) {
				t.Fatalf("sequence: got %d, want %d", p.Seq, n)
			}
			if len(p.Events) != 1 || p.Events[0].Kind != KindStarted ||
				p.Events[0].DeviceID != "D-01" || p.Events[0].At != 1735689600000 {
				t.Fatalf("unexpected start events after reopen: %+v", p.Events)
			}
			if n == 2 {
				receiveNormal(t, p, s, normalSample{"D-01", 1735689604000, 25.5})
			}
		})
	}
}
