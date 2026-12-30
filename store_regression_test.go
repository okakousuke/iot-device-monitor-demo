package main

import "testing"

// saveNormal は、新しい保存先に測定を記録して正常に閉じ、その場所を返す。
func saveNormal(t *testing.T, samples ...normalSample) string {
	t.Helper()
	dir := t.TempDir()
	if err := writeData(dir, normalDevices(), nil, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	withNormalStore(t, dir, func(s *Store, p *persisted) {
		receiveNormal(t, p, s, samples...)
	})
	return dir
}

func checkSeq(t *testing.T, p *persisted, want int64) {
	t.Helper()
	if p.Seq != want {
		t.Fatalf("sequence: got %d, want %d", p.Seq, want)
	}
}

func TestP01ReopenMultipleDevices(t *testing.T) {
	dir := saveNormal(t,
		normalSample{"D-01", 1735689600000, 25},
		normalSample{"D-03", 1735689601000, 31},
	)
	withNormalStore(t, dir, func(_ *Store, p *persisted) {
		checkNormalHistory(t, p, "D-01", []Reading{{At: 1735689600000, Temperature: 25}})
		checkNormalHistory(t, p, "D-03", []Reading{{At: 1735689601000, Temperature: 31}})
		checkRegressionList(t, "events", p.Events, []Event{
			{ID: 2, DeviceID: "D-03", Kind: "started", From: "waiting", To: "normal", At: 1735689601000, Temperature: regressionTemp(31)},
			{ID: 1, DeviceID: "D-01", Kind: "started", From: "waiting", To: "normal", At: 1735689600000, Temperature: regressionTemp(25)},
		})
		checkSeq(t, p, 2)
	})
}

func TestP02ReopenHistoryLimit(t *testing.T) {
	var samples []normalSample
	for _, s := range regressionSeries(0, 90) {
		samples = append(samples, normalSample{"D-01", s.At, s.Temperature})
	}
	dir := saveNormal(t, samples...)
	withNormalStore(t, dir, func(_ *Store, p *persisted) {
		checkNormalHistory(t, p, "D-01", regressionSeries(1, 90))
		checkRegressionList(t, "events", p.Events, []Event{
			{ID: 1, DeviceID: "D-01", Kind: "started", From: "waiting", To: "normal", At: 1735689600000, Temperature: regressionTemp(20)},
		})
		checkSeq(t, p, 91)
	})
}

func TestP03ReopenWarningAndRecovery(t *testing.T) {
	dir := saveNormal(t,
		normalSample{"D-01", 1735689600000, 75},
		normalSample{"D-01", 1735689601000, 25},
	)
	withNormalStore(t, dir, func(_ *Store, p *persisted) {
		checkNormalHistory(t, p, "D-01", []Reading{
			{At: 1735689600000, Temperature: 75},
			{At: 1735689601000, Temperature: 25},
		})
		if got := p.find("D-01").FaultSince; got != 0 {
			t.Fatalf("faultSince: got %d, want 0", got)
		}
		checkRegressionList(t, "events", p.Events, []Event{
			{ID: 2, DeviceID: "D-01", Kind: "recovered", From: "warning", To: "normal", At: 1735689601000, Temperature: regressionTemp(25), DurationMs: 1000},
			{ID: 1, DeviceID: "D-01", Kind: "started", From: "waiting", To: "warning", At: 1735689600000, Temperature: regressionTemp(75)},
		})
		checkRegressionList(t, "notices", p.Notices, []Notice{
			{ID: 2, DeviceID: "D-01", Kind: "recovered", At: 1735689601000, Temperature: regressionTemp(25)},
			{ID: 1, DeviceID: "D-01", Kind: "warning", At: 1735689600000, Temperature: regressionTemp(75)},
		})
		if p.EventID != 2 || p.NoticeID != 2 {
			t.Fatalf("last IDs: got event %d, notice %d; want 2, 2", p.EventID, p.NoticeID)
		}
		checkSeq(t, p, 2)
	})
}
