package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func kinds(m *Monitor) []NoticeKind { // 古い順
	out := []NoticeKind{}
	for i := len(m.p.Notices) - 1; i >= 0; i-- {
		out = append(out, m.p.Notices[i].Kind)
	}
	return out
}

func wantKinds(t *testing.T, m *Monitor, want ...NoticeKind) {
	t.Helper()
	if got := kinds(m); !reflect.DeepEqual(got, append([]NoticeKind{}, want...)) {
		t.Fatalf("通知 = %v, want %v", got, want)
	}
	if err := m.p.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestNoticesFollowFaultAndRecovery(t *testing.T) {
	m, c, _ := newTestMonitor()
	advance(m, c, 60_000)
	wantKinds(t, m) // 初回待ちは通知しない
	mustReceive(t, m, ptr(40))
	wantKinds(t, m) // 正常な受信の開始も通知しない
	advance(m, c, missingAfterMs)
	wantKinds(t, m, NoticeMissing)
	if n := m.p.Notices[0]; n.DeviceID != "D-01" || n.At != c.now() || *n.Temperature != 40 {
		t.Fatalf("notice = %+v", n)
	}
	advance(m, c, offlineAfterMs-missingAfterMs)
	wantKinds(t, m, NoticeMissing, NoticeOffline)
	advance(m, c, 10*noticeCooldownMs)
	wantKinds(t, m, NoticeMissing, NoticeOffline) // 続いている間は繰り返さない
	mustReceive(t, m, ptr(80))
	wantKinds(t, m, NoticeMissing, NoticeOffline, NoticeWarning)
	mustReceive(t, m, ptr(41))
	wantKinds(t, m, NoticeMissing, NoticeOffline, NoticeWarning, NoticeRecovered)
}

// しきい値の前後で変動しても通知は増えず、履歴にはすべて残る。
func TestFlappingDoesNotRepeatNotices(t *testing.T) {
	m, c, _ := newTestMonitor()
	flap := func(ms int64) {
		for i := int64(0); i < ms/2_000; i++ {
			mustReceive(t, m, ptr([]float64{70, 69.9}[i%2]))
			advance(m, c, 2_000)
		}
	}
	flap(56_000)
	wantKinds(t, m, NoticeWarning, NoticeRecovered)
	if n := len(m.p.Events); n != 28 {
		t.Fatalf("履歴 = %d件", n)
	}
	flap(600_000)
	if n := len(m.p.Notices); n > 2+2*11 {
		t.Fatalf("約11分で %d件の通知", n)
	}
	last := map[NoticeKind]int64{}
	for i := len(m.p.Notices) - 1; i >= 0; i-- {
		n := m.p.Notices[i]
		if at, ok := last[n.Kind]; ok && n.At-at < noticeCooldownMs {
			t.Fatalf("%s を %dミリ秒で繰り返した", n.Kind, n.At-at)
		}
		last[n.Kind] = n.At
	}
}

// 見送った通知の状態が続いた場合は、間隔が過ぎた時点で通知する。最後の通知が「復旧」のまま残らない。
func TestSuppressedNoticeIsSentWhenFaultContinues(t *testing.T) {
	m, c, _ := newTestMonitor()
	keep := func(temp float64, ms int64) {
		for ; ms > 0; ms -= 1_000 {
			mustReceive(t, m, &temp)
			advance(m, c, 1_000)
		}
	}
	keep(80, 5_000)
	keep(40, 5_000)
	keep(80, 49_000) // 最初の警告から59秒
	wantKinds(t, m, NoticeWarning, NoticeRecovered)
	keep(80, 2_000)
	wantKinds(t, m, NoticeWarning, NoticeRecovered, NoticeWarning)
	keep(40, 1_000) // 復旧の通知から60秒未満
	wantKinds(t, m, NoticeWarning, NoticeRecovered, NoticeWarning)
	keep(40, 10_000)
	wantKinds(t, m, NoticeWarning, NoticeRecovered, NoticeWarning, NoticeRecovered)
}

func TestNoticesArePerDevice(t *testing.T) {
	m, c, _ := newTestMonitor()
	for _, id := range []string{"D-01", "D-02", "D-03"} {
		if err := m.Receive(id, ptr(90)); err != nil {
			t.Fatal(err)
		}
	}
	wantKinds(t, m, NoticeWarning, NoticeWarning, NoticeWarning)
	advance(m, c, offlineAfterMs)
	if n := len(m.p.Notices); n != 9 {
		t.Fatalf("通知 = %d件", n)
	}
}

func TestNoticesSurviveRestartWithoutRepeating(t *testing.T) {
	h := startAt(t, t.TempDir(), t0)
	mustReceive(t, h.Monitor, ptr(40))
	advance(h.Monitor, h.clock, offlineAfterMs)
	before := h.dump()
	h = h.restart(10 * noticeCooldownMs)
	advance(h.Monitor, h.clock, 5_000)
	if got := h.dump(); got != before {
		t.Fatalf("再起動で通知が変わった\n got %s\nwant %s", got, before)
	}
	mustReceive(t, h.Monitor, ptr(40))
	wantKinds(t, h.Monitor, NoticeMissing, NoticeOffline, NoticeRecovered)
}

func TestNoticeLimitAndStoreFailure(t *testing.T) {
	m, c, s := newTestMonitor()
	for i := range maxNotices + 10 {
		mustReceive(t, m, ptr([]float64{80, 40}[i%2]))
		c.ms.Add(noticeCooldownMs)
	}
	if n := len(m.p.Notices); n != maxNotices {
		t.Fatalf("通知 = %d件", n)
	}
	if err := m.p.validate(); err != nil {
		t.Fatal(err)
	}
	id := m.p.NoticeID
	s.err = os.ErrPermission
	if m.Receive("D-01", ptr(80)) == nil || m.p.NoticeID != id {
		t.Fatal("保存できない通知を反映した")
	}
	s.err = nil
	mustReceive(t, m, ptr(80))
	if m.p.NoticeID != id+1 {
		t.Fatal("保存の回復後に通知されない")
	}
}

// 通知の機能がない旧版のデータも読み込め、続いている障害を1回だけ通知する。
func TestDataWithoutNoticesLoads(t *testing.T) {
	p := sampleState(t)
	b, _ := json.Marshal(p)
	var raw map[string]any
	json.Unmarshal(b, &raw)
	delete(raw, "notices")
	delete(raw, "noticeId")
	for _, d := range raw["devices"].([]any) {
		delete(d.(map[string]any), "notified")
	}
	b, _ = json.Marshal(raw)
	dir := t.TempDir()
	for name, body := range map[string]string{"state.json": string(b), "journal.jsonl": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := startAt(t, dir, t0+100_000)
	advance(h.Monitor, h.clock, 2_000)
	wantKinds(t, h.Monitor, NoticeWarning, NoticeOffline) // D-02 警告、D-03 オフライン
}
