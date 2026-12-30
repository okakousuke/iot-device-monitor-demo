package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
)

func takeSnapshot(t *testing.T, m *Monitor, u Viewer, clients []string) []byte {
	t.Helper()
	data, err := m.SnapshotJSON(u, clients)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// decodeSnapshot は、画面と同様にキーの大文字・小文字を区別して読み取る。数値はfloat64になる。
func decodeSnapshot(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var snap map[string]any
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatalf("invalid snapshot %s: %v", data, err)
	}
	return snap
}

func checkSnapshotValue(t *testing.T, snap map[string]any, key string, want any) {
	t.Helper()
	if got, ok := snap[key]; !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got %v (present: %t), want %v", key, got, ok, want)
	}
}

// checkSnapshotDevice は、機器が6台あることと、D-01の状態と測定を確認する。
func checkSnapshotDevice(t *testing.T, snap map[string]any, state string, history ...any) {
	t.Helper()
	devices, _ := snap["devices"].([]any)
	if len(devices) != 6 {
		t.Fatalf("device count: got %d, want 6", len(devices))
	}
	for _, v := range devices {
		d, _ := v.(map[string]any)
		if d["id"] != "D-01" {
			continue
		}
		if d["state"] != state || !reflect.DeepEqual(d["history"], history) {
			t.Fatalf("D-01: got state %v, history %v; want %s, %v", d["state"], d["history"], state, history)
		}
		return
	}
	t.Fatal("missing device D-01")
}

func checkSameShared(t *testing.T, got, want map[string]any) {
	t.Helper()
	for _, key := range []string{"devices", "events", "notices"} {
		checkSnapshotValue(t, got, key, want[key])
	}
}

func TestJ01SnapshotTimeAdvances(t *testing.T) {
	r := newMonitorRig()
	r.receive(t, 0, "D-01", 25)
	u := Viewer{Name: "user-a", Role: RoleViewer}
	first := decodeSnapshot(t, takeSnapshot(t, r.m, u, []string{}))
	r.at = regressionStart + 1000
	second := decodeSnapshot(t, takeSnapshot(t, r.m, u, []string{}))

	checkSnapshotValue(t, first, "now", 1735689600000.0)
	checkSnapshotValue(t, second, "now", 1735689601000.0)
	checkSameShared(t, second, first)
	for _, snap := range []map[string]any{first, second} {
		checkSnapshotDevice(t, snap, "normal", map[string]any{"at": 1735689600000.0, "temperature": 25.0})
	}
}

func TestJ02SnapshotIsImmutable(t *testing.T) {
	r := newMonitorRig()
	u := Viewer{Name: "user-a", Role: RoleViewer}
	r.receive(t, 0, "D-01", 25)
	before := takeSnapshot(t, r.m, u, []string{})
	saved := bytes.Clone(before)
	r.receive(t, 1000, "D-01", 72)
	after := takeSnapshot(t, r.m, u, []string{})
	if !bytes.Equal(before, saved) {
		t.Fatalf("old snapshot changed:\n got %s\nwant %s", before, saved)
	}

	reading1 := map[string]any{"at": 1735689600000.0, "temperature": 25.0}
	reading2 := map[string]any{"at": 1735689601000.0, "temperature": 72.0}
	started := map[string]any{
		"id": 1.0, "deviceId": "D-01", "kind": "started", "from": "waiting", "to": "normal",
		"at": 1735689600000.0, "temperature": 25.0,
	}
	fault := map[string]any{
		"id": 2.0, "deviceId": "D-01", "kind": "fault", "from": "normal", "to": "warning",
		"at": 1735689601000.0, "temperature": 72.0,
	}
	notice := map[string]any{
		"id": 1.0, "deviceId": "D-01", "kind": "warning", "at": 1735689601000.0, "temperature": 72.0,
	}

	old := decodeSnapshot(t, before)
	checkSnapshotValue(t, old, "now", 1735689600000.0)
	checkSnapshotDevice(t, old, "normal", reading1)
	checkSnapshotValue(t, old, "events", []any{started})
	checkSnapshotValue(t, old, "notices", []any{})

	latest := decodeSnapshot(t, after)
	checkSnapshotValue(t, latest, "now", 1735689601000.0)
	checkSnapshotDevice(t, latest, "warning", reading1, reading2)
	checkSnapshotValue(t, latest, "events", []any{fault, started})
	checkSnapshotValue(t, latest, "notices", []any{notice})
}

func TestJ03SnapshotPerUser(t *testing.T) {
	r := newMonitorRig()
	r.receive(t, 0, "D-01", 75)
	if err := r.m.MarkRead("user-a", 1); err != nil {
		t.Fatal(err)
	}
	var first map[string]any
	// 共通部分を使い回しても、直前の利用者の情報が残らないことを確認する。
	for i, tc := range []struct {
		name        string
		clients     []string
		readThrough float64
		wantClients []any
	}{
		{"user-a", []string{"D-02"}, 1, []any{"D-02"}},
		{"user-b", []string{"D-03", "D-04"}, 0, []any{"D-03", "D-04"}},
		{"user-a", []string{"D-02"}, 1, []any{"D-02"}},
	} {
		snap := decodeSnapshot(t, takeSnapshot(t, r.m, Viewer{Name: tc.name, Role: RoleViewer}, tc.clients))
		checkSnapshotValue(t, snap, "user", map[string]any{"name": tc.name, "role": "viewer"})
		checkSnapshotValue(t, snap, "readThrough", tc.readThrough)
		checkSnapshotValue(t, snap, "clients", tc.wantClients)
		if i == 0 {
			first = snap
			checkSnapshotDevice(t, snap, "warning", map[string]any{"at": 1735689600000.0, "temperature": 75.0})
			if notices, _ := snap["notices"].([]any); len(notices) != 1 {
				t.Fatalf("notices: got %d, want 1", len(notices))
			}
		}
		checkSameShared(t, snap, first)
	}
}

func TestJ04ConcurrentSnapshots(t *testing.T) {
	r := newMonitorRig()
	r.p.AuditID = 7
	r.receive(t, 0, "D-01", 25)

	type result struct {
		data []byte
		err  error
	}
	viewers := [2]Viewer{{Name: "admin-a", Role: RoleAdmin}, {Name: "viewer-b", Role: RoleViewer}}
	var results [32]result
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i].data, results[i].err = r.m.SnapshotJSON(viewers[i%2], []string{})
		}()
	}
	// 共通部分のJSONがまだない状態から、一斉に取得する。
	close(start)
	wg.Wait()

	var first map[string]any
	for i, res := range results {
		if res.err != nil {
			t.Fatalf("snapshot %d: %v", i, res.err)
		}
		snap := decodeSnapshot(t, res.data)
		if i == 0 {
			first = snap
		}
		checkSnapshotValue(t, snap, "now", 1735689600000.0)
		checkSnapshotDevice(t, snap, "normal", map[string]any{"at": 1735689600000.0, "temperature": 25.0})
		checkSameShared(t, snap, first)
		if i%2 == 0 {
			checkSnapshotValue(t, snap, "user", map[string]any{"name": "admin-a", "role": "admin"})
			checkSnapshotValue(t, snap, "auditId", 7.0)
			continue
		}
		checkSnapshotValue(t, snap, "user", map[string]any{"name": "viewer-b", "role": "viewer"})
		if id, ok := snap["auditId"]; ok {
			t.Fatalf("snapshot %d: viewer received auditId %v", i, id)
		}
	}
}
