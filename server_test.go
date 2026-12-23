package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T) (*httptest.Server, *Monitor, *memStore) {
	t.Helper()
	s := &memStore{}
	m := newMonitor(defaultState(), s, wallClock)
	srv := httptest.NewServer(newHandler(m, testAuth(t, t.TempDir(), time.Now), t.TempDir()))
	t.Cleanup(srv.Close)
	return srv, m, s
}

func newServer(t *testing.T, h http.Handler) (url string) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

// send は要求を送る。headers に Cookie か Authorization がなければ、管理者として送る。
func send(t *testing.T, method, url, contentType, body string, headers ...string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if !slices.Contains(headers, "Cookie") && !slices.Contains(headers, "Authorization") {
		req.Header.Set("Cookie", cookie(url, adminToken))
	}
	for i := 0; i < len(headers); i += 2 {
		if headers[i] == "Host" {
			req.Host = headers[i+1]
		} else {
			req.Header.Set(headers[i], headers[i+1])
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var v struct{ Error string }
	json.NewDecoder(res.Body).Decode(&v)
	return res.StatusCode, v.Error
}

func TestInputValidation(t *testing.T) {
	srv, m, _ := newTestServer(t)
	const js = "application/json"
	for _, tc := range []struct {
		name, path, ct, body string
		want                 int
	}{
		{"正常", "/api/readings", js, `{"deviceId":"D-01","temperature":21.5}`, 204},
		{"charset付き", "/api/readings", js + "; charset=utf-8", `{"deviceId":"D-01","temperature":21.5}`, 204},
		{"下限", "/api/readings", js, `{"deviceId":"D-01","temperature":-50}`, 204},
		{"下限未満", "/api/readings", js, `{"deviceId":"D-01","temperature":-50.01}`, 400},
		{"上限超過", "/api/readings", js, `{"deviceId":"D-01","temperature":150.01}`, 400},
		{"桁あふれ", "/api/readings", js, `{"deviceId":"D-01","temperature":1e999}`, 400},
		{"温度なし", "/api/readings", js, `{"deviceId":"D-01"}`, 400},
		{"温度null", "/api/readings", js, `{"deviceId":"D-01","temperature":null}`, 400},
		{"温度が文字列", "/api/readings", js, `{"deviceId":"D-01","temperature":"40"}`, 400},
		{"未知の項目", "/api/readings", js, `{"deviceId":"D-01","temperature":40,"at":1}`, 400},
		{"余分なデータ", "/api/readings", js, `{"deviceId":"D-01","temperature":40}{}`, 400},
		{"配列", "/api/readings", js, `[]`, 400},
		{"空", "/api/readings", js, ``, 400},
		{"途中で終わるJSON", "/api/readings", js, `{"deviceId":`, 400},
		{"未登録の機器", "/api/readings", js, `{"deviceId":"D-99","temperature":40}`, 404},
		{"大きすぎる本文", "/api/readings", js, `{"deviceId":"` + strings.Repeat("x", 2000) + `"}`, 413},
		{"Content-Type違い", "/api/readings", "text/plain", `{"deviceId":"D-01","temperature":40}`, 415},
		{"Content-Typeなし", "/api/readings", "", `{"deviceId":"D-01","temperature":40}`, 415},
		{"ハートビート", "/api/heartbeats", js, `{"deviceId":"D-01"}`, 204},
		{"ハートビート未登録", "/api/heartbeats", js, `{"deviceId":""}`, 404},
		{"モード", "/api/simulator", js, `{"deviceId":"D-01","mode":"down"}`, 204},
		{"不正なモード", "/api/simulator", js, `{"deviceId":"D-01","mode":"DOWN"}`, 400},
		{"モード未登録", "/api/simulator", js, `{"deviceId":"D-99","mode":"down"}`, 404},
		{"存在しないAPI", "/api/unknown", js, `{}`, 404},
	} {
		got, msg := send(t, "POST", srv.URL+tc.path, tc.ct, tc.body)
		if got != tc.want || (got != 204) != (msg != "") {
			t.Errorf("%s: status = %d (%q), want %d", tc.name, got, msg, tc.want)
		}
	}
	if d := m.p.find("D-01"); len(d.History) != 3 || d.Mode != ModeDown {
		t.Errorf("不正な入力が反映された: %+v", d)
	}
	if got, _ := send(t, "GET", srv.URL+"/api/readings", "", ""); got != 404 {
		t.Errorf("GET readings = %d", got)
	}
	if got, _ := send(t, "POST", srv.URL+"/", js, "{}"); got != 405 {
		t.Errorf("POST / = %d", got)
	}
}

func TestRejectsOtherOriginsAndHosts(t *testing.T) {
	srv, m, _ := newTestServer(t)
	body := `{"deviceId":"D-01","mode":"down"}`
	for name, h := range map[string][]string{
		"別オリジン": {"Origin", "https://evil.example"},
		"別サイト":  {"Sec-Fetch-Site", "cross-site"},
		"別ホスト名": {"Host", "evil.example"},
	} {
		if got, _ := send(t, "POST", srv.URL+"/api/simulator", "application/json", body, h...); got != 403 {
			t.Errorf("%s: status = %d, want 403", name, got)
		}
	}
	if m.p.find("D-01").Mode != ModeNormal {
		t.Error("拒否した要求が反映された")
	}
	if got, _ := send(t, "GET", srv.URL+"/api/state", "", "", "Host", "evil.example"); got != 403 {
		t.Errorf("GET state with foreign host = %d, want 403", got)
	}
}

func TestStoreFailureReturns500(t *testing.T) {
	srv, _, s := newTestServer(t)
	s.err = errors.New("secret path C:/data")
	got, msg := send(t, "POST", srv.URL+"/api/heartbeats", "application/json", `{"deviceId":"D-01"}`)
	if got != 500 || msg != errStore.Error() {
		t.Fatalf("status = %d, message = %q", got, msg)
	}
}

type stream struct {
	cancel context.CancelFunc
	res    *http.Response
	scan   *bufio.Scanner
}

func openStream(t *testing.T, url string) *stream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", url+"/api/events", nil)
	req.Header.Set("Cookie", cookie(url, adminToken))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(nil, 1<<20)
	return &stream{cancel, res, sc}
}

func (s *stream) next(t *testing.T) Snapshot {
	t.Helper()
	for s.scan.Scan() {
		if data, ok := strings.CutPrefix(s.scan.Text(), "data: "); ok {
			var v Snapshot
			if err := json.Unmarshal([]byte(data), &v); err != nil {
				t.Fatal(err)
			}
			return v
		}
	}
	t.Fatalf("stream ended: %v", s.scan.Err())
	return Snapshot{}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timeout: %s", what)
}

func TestStreamPushesChangesAndReconnects(t *testing.T) {
	t.Parallel()
	srv, m, _ := newTestServer(t)
	a, b := openStream(t, srv.URL), openStream(t, srv.URL)
	if ct := a.res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type = %q", ct)
	}
	if v := a.next(t); len(v.Devices) != 6 || v.Events == nil || v.Limits.WarningTemp != warningTemp {
		t.Fatalf("first snapshot = %+v", v)
	}
	b.next(t)
	sent := time.Now()
	if err := m.Receive("D-01", ptr(88)); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*stream{a, b} {
		if v := s.next(t); v.Devices[0].State != StateWarning || len(v.Events) != 1 {
			t.Fatalf("snapshot = %+v", v.Devices[0])
		}
	}
	if d := time.Since(sent); d >= streamInterval/2 {
		t.Errorf("変更が定期送信まで届かなかった: %v", d)
	}
	a.cancel()
	waitFor(t, "切断した接続の解放", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return len(m.subs) == 1 })
	if err := m.Receive("D-01", ptr(30)); err != nil { // 切断中の変更
		t.Fatal(err)
	}
	if v := openStream(t, srv.URL).next(t); v.Devices[0].State != StateNormal || len(v.Events) != 2 {
		t.Fatalf("再接続後に最新の状態が届かない: %+v", v.Devices[0])
	}
	b.next(t)
	b.next(t) // 変更がなくても定期的に届く
}

func TestStreamLimit(t *testing.T) {
	srv, _, _ := newTestServer(t)
	var last *stream
	for range maxStreams {
		last = openStream(t, srv.URL)
		last.next(t)
	}
	if s := openStream(t, srv.URL); s.res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", s.res.StatusCode)
	}
	last.cancel()
	waitFor(t, "空きができた後の再接続", func() bool { return openStream(t, srv.URL).res.StatusCode == 200 })
}

func TestSimulatedTemperatures(t *testing.T) {
	for i := range 6 {
		for step := range 2_000 {
			if v := simulatedTemp(i, step, ModeNormal); v >= warningTemp || v < minTemp {
				t.Fatalf("device %d step %d: normal = %v", i, step, v)
			}
			if v := simulatedTemp(i, step, ModeHot); v < warningTemp || v > maxTemp {
				t.Fatalf("device %d step %d: hot = %v", i, step, v)
			}
		}
	}
}
