package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type harness struct {
	t     *testing.T
	dir   string
	clock *fakeClock
	store *Store
	*Monitor
}

func startAt(t *testing.T, dir string, now int64) *harness {
	t.Helper()
	store, p, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Prepare(); err != nil {
		t.Fatal(errors.Join(err, store.Close()))
	}
	c := &fakeClock{}
	c.ms.Store(now)
	h := &harness{t, dir, c, store, newMonitor(p, store, c.now)}
	t.Cleanup(func() { h.store.Close() })
	return h
}

func (h *harness) restart(downtime int64) *harness {
	h.t.Helper()
	if err := h.store.Close(); err != nil {
		h.t.Fatal(err)
	}
	return startAt(h.t, h.dir, h.clock.now()+downtime)
}

func (h *harness) dump() string {
	b, err := json.Marshal(h.p)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

func TestRestartRestoresStateAndOngoingFault(t *testing.T) {
	h := startAt(t, t.TempDir(), t0)
	mustReceive(t, h.Monitor, ptr(42.5))
	if err := h.SetMode("D-01", ModeDown); err != nil {
		t.Fatal(err)
	}
	advance(h.Monitor, h.clock, offlineAfterMs)
	before := h.dump()

	h = h.restart(600_000)
	if got := h.dump(); got != before {
		t.Fatalf("restored state differs\n got %s\nwant %s", got, before)
	}
	advance(h.Monitor, h.clock, 1_000)
	wantState(t, h.Monitor, StateOffline)
	mustReceive(t, h.Monitor, ptr(43))
	wantState(t, h.Monitor, StateNormal)
	if e, want := h.p.Events[0], int64(offlineAfterMs-missingAfterMs+600_000+1_000); e.DurationMs != want {
		t.Fatalf("duration = %d, want %d", e.DurationMs, want)
	}
}

func TestMonitorDowntimeIsNotAnOutage(t *testing.T) {
	h := startAt(t, t.TempDir(), t0)
	mustReceive(t, h.Monitor, ptr(42))
	h = h.restart(3_600_000)
	advance(h.Monitor, h.clock, missingAfterMs-1)
	wantState(t, h.Monitor, StateNormal)
	advance(h.Monitor, h.clock, 1)
	wantState(t, h.Monitor, StateMissing)
}

func TestTornLastLineIsDropped(t *testing.T) {
	h := startAt(t, t.TempDir(), t0)
	mustReceive(t, h.Monitor, ptr(42))
	before := h.dump()
	if _, err := h.store.f.WriteAt([]byte(`{"seq":2,"deviceId":"D-0`), h.store.size); err != nil {
		t.Fatal(err)
	}
	h = h.restart(0)
	if got := h.dump(); got != before {
		t.Fatalf("got %s\nwant %s", got, before)
	}
	mustReceive(t, h.Monitor, ptr(43)) // 取り除いた位置から正しく追記できる
	after := h.dump()
	if got := h.restart(0).dump(); got != after {
		t.Fatalf("got %s\nwant %s", got, after)
	}
}

// wantCorrupt は壊れたデータを置き、起動が明示的なエラーで止まり、原本が残ることを確認する。
func wantCorrupt(t *testing.T, files map[string]string, want string) {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // 失敗後にロックが残らず、2回目も同じ理由で止まる
		_, _, err := openStore(dir)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "元のファイルは変更していません") {
			t.Fatalf("err = %v, want %q", err, want)
		}
	}
	for name, body := range files {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != body {
			t.Fatalf("%s が変更された: %v", name, err)
		}
	}
}

func TestCorruptJournalStopsStartup(t *testing.T) {
	line := func(seq int, rest string) string {
		return fmt.Sprintf(`{"seq":%d,"deviceId":"D-01",%s}`+"\n", seq, rest)
	}
	ev := func(id int, device, to string) string {
		return fmt.Sprintf(`"events":[{"id":%d,"deviceId":"%s","kind":"started","from":"waiting","to":"%s","at":%d,"temperature":40}]`, id, device, to, t0)
	}
	seen := fmt.Sprintf(`"seenAt":%d`, t0)
	good := line(1, seen)
	hot := strings.Replace(ev(1, "D-01", "warning"), "40}", "85}", 1)
	for name, tc := range map[string]struct{ body, want string }{
		"不正なJSON":   {good + "broken\n" + line(2, seen), "2 行目"},
		"null":      {"null\n", "通し番号（0）が不正"},
		"番号の欠落":     {good + line(3, seen), "通し番号 3 が連続していません"},
		"番号の重複":     {good + line(1, seen), "通し番号 1 が連続していません"},
		"途中から始まる":   {line(2, seen), "通し番号 2 が連続していません"},
		"未登録の機器":    {strings.Replace(good, "D-01", "D-99", 1), "登録されていない機器ID"},
		"変更なし":      {line(1, `"mode":""`), "変更の内容がありません"},
		"不正なモード":    {line(1, `"mode":"x"`), "動作モード"},
		"負の日時":      {line(1, `"seenAt":-1`), "受信日時"},
		"範囲外の温度":    {line(1, seen+`,"temperature":151`), "温度が不正"},
		"不正な状態":     {line(1, seen+","+ev(1, "D-01", "x")), "履歴の状態"},
		"別の機器の通知":   {line(1, fmt.Sprintf(`"notice":{"id":1,"deviceId":"D-02","kind":"missing","at":%d}`, t0)), "一致しません"},
		"通知の種類が不正":  {line(1, fmt.Sprintf(`"notice":{"id":1,"deviceId":"D-01","kind":"x","at":%d}`, t0)), "通知の種類"},
		"別の機器の履歴":   {line(1, seen+","+ev(1, "D-02", "normal")), "一致しません"},
		"測定値のない正常":  {line(1, seen+","+ev(1, "D-01", "normal")), "測定値の有無が矛盾"},
		"高温なのに正常":   {line(1, seen+`,"temperature":85,`+ev(1, "D-01", "normal")), "温度（85℃）が矛盾"},
		"低温なのに警告":   {line(1, seen+`,"temperature":40,`+hot), "温度（40℃）が矛盾"},
		"履歴だけ高温で正常": {line(1, seen+`,"temperature":40,`+strings.Replace(ev(1, "D-01", "normal"), "40}", "85}", 1)), "履歴の状態"},
		"後の行で隠れる矛盾": {line(1, seen+`,"temperature":40,`+ev(1, "D-01", "normal")) +
			line(2, seen+`,"temperature":85`) + line(3, seen+`,"temperature":41`), "2 行目"},
	} {
		t.Run(name, func(t *testing.T) { wantCorrupt(t, map[string]string{"journal.jsonl": tc.body}, tc.want) })
	}
}

// sampleState は、正常・障害中・初回待ちの機器を含む有効な全状態を返す。
func sampleState(t testing.TB) *persisted {
	t.Helper()
	m, c, _ := newTestMonitor()
	for id, temp := range map[string]float64{"D-01": 40, "D-02": 80, "D-03": 50} {
		if err := m.Receive(id, &temp); err != nil {
			t.Fatal(err)
		}
	}
	for range 5 {
		advance(m, c, 4_000)
		for _, id := range []string{"D-01", "D-02"} {
			if err := m.Receive(id, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := m.p.validate(); err != nil {
		t.Fatal(err)
	}
	return m.p
}

func setLatest(p *persisted, id string, temp float64) {
	h := p.find(id).History
	h[len(h)-1].Temperature = temp
}

func TestCorruptSnapshotStopsStartup(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*persisted)
		want string
	}{
		"機器がすべてnull": {func(p *persisted) { p.Devices = []*Device{nil} }, "devices[0] が null"},
		"機器の一部がnull": {func(p *persisted) { p.Devices[5] = nil }, "devices[5] が null"},
		"機器なし":       {func(p *persisted) { p.Devices = nil }, "D-01 の情報がありません"},
		"機器の不足":      {func(p *persisted) { p.Devices = p.Devices[:5] }, "D-06 の情報がありません"},
		"空のID":       {func(p *persisted) { p.Devices[0].ID = "" }, "機器IDが空"},
		"重複ID":       {func(p *persisted) { p.Devices[0].ID = "D-02" }, `"D-02" が重複`},
		"未登録のID":     {func(p *persisted) { p.Devices[0].ID = "D-99" }, "登録されていない機器ID"},
		"不正なモード":     {func(p *persisted) { p.Devices[0].Mode = "x" }, "動作モード"},
		"名前なし":       {func(p *persisted) { p.Devices[0].Name = "" }, "名前または場所"},
		"状態なし":       {func(p *persisted) { p.Devices[0].State = "" }, `状態 "" が不正`},
		"負の日時":       {func(p *persisted) { p.Devices[0].LastSeen = -1 }, "lastSeen の日時"},
		"秒単位の日時":     {func(p *persisted) { p.Devices[0].StateSince = t0 / 1000 }, "stateSince の日時"},
		"遠い未来の日時":    {func(p *persisted) { p.Devices[2].FaultSince = maxTime }, "faultSince の日時"},
		"障害の開始なし":    {func(p *persisted) { p.Devices[2].FaultSince = 0 }, "faultSince（0）が矛盾"},
		"最終受信なし":     {func(p *persisted) { p.Devices[0].LastSeen = 0 }, "lastSeen がありません"},
		"測定値なし":      {func(p *persisted) { p.Devices[0].History = nil }, "history がありません"},
		"測定値と状態の矛盾":  {func(p *persisted) { p.Devices[0].History = []Reading{} }, "測定値の有無"},
		"高温なのに正常":    {func(p *persisted) { setLatest(p, "D-01", 85) }, `"normal" と温度（85℃）が矛盾`},
		"しきい値なのに正常":  {func(p *persisted) { setLatest(p, "D-01", 70) }, `"normal" と温度（70℃）が矛盾`},
		"低温なのに警告":    {func(p *persisted) { setLatest(p, "D-02", 40) }, `"warning" と温度（40℃）が矛盾`},
		"しきい値未満で警告":  {func(p *persisted) { setLatest(p, "D-02", 69.9) }, `"warning" と温度（69.9℃）が矛盾`},
		"範囲外の測定値":    {func(p *persisted) { p.Devices[0].History[0].Temperature = 200 }, "history[0]"},
		"履歴なし":       {func(p *persisted) { p.Events = nil }, "events がありません"},
		"履歴IDの重複":    {func(p *persisted) { p.Events[1].ID = p.Events[0].ID }, "履歴IDが連続していません"},
		"履歴の機器が不明":   {func(p *persisted) { p.Events[0].DeviceID = "x" }, "登録されていない機器ID"},
		"履歴の種別が不正":   {func(p *persisted) { p.Events[0].Kind = "x" }, "履歴の種別"},
		"採番の不一致":     {func(p *persisted) { p.EventID++ }, "一致しません"},
		"通知の種類が不正":   {func(p *persisted) { p.Notices[0].Kind = "x" }, "通知の種類"},
		"通知の温度が矛盾":   {func(p *persisted) { p.Notices[len(p.Notices)-1].Temperature = ptr(40) }, "通知の状態"},
		"通知の機器が不明":   {func(p *persisted) { p.Notices[0].DeviceID = "x" }, "登録されていない機器ID"},
		"通知の採番の不一致":  {func(p *persisted) { p.NoticeID++ }, "一致しません"},
		"通知IDの重複":    {func(p *persisted) { p.Notices[1].ID = p.Notices[0].ID }, "通知IDが連続していません"},
		"最後の通知と不一致":  {func(p *persisted) { p.Devices[2].Notified = NoticeRecovered }, "最後の通知"},
		"負の通し番号":     {func(p *persisted) { p.Seq = -1 }, "負の値"},
	} {
		t.Run(name, func(t *testing.T) {
			p := sampleState(t)
			tc.edit(p)
			b, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			wantCorrupt(t, map[string]string{"state.json": string(b), "journal.jsonl": ""}, tc.want)
		})
	}
	b, _ := json.Marshal(sampleState(t))
	good := string(b)
	for name, tc := range map[string]struct{ body, want string }{
		"空のファイル":   {"", "state.json"},
		"途切れたJSON": {good[:len(good)/2], "state.json"},
		"null":     {"null", "D-01 の情報がありません"},
		"型違い":      {strings.Replace(good, `"seq":`, `"seq":"x","z":`, 1), "cannot unmarshal"},
		"温度の欠落":    {strings.Replace(good, `{"temperature":40,`, `{`, 1), "temperature または at がありません"},
		"測定値がnull": {strings.Replace(good, `"history":[`, `"history":[null,`, 1), "temperature または at がありません"},
	} {
		if tc.body == good {
			t.Fatalf("%s: テストデータを変更できていない", name)
		}
		t.Run(name, func(t *testing.T) { wantCorrupt(t, map[string]string{"state.json": tc.body}, tc.want) })
	}
}

func TestValidAndOlderSnapshotsLoad(t *testing.T) {
	b, _ := json.Marshal(sampleState(t))
	want := string(b)
	for name, body := range map[string]string{
		"現在の形式": want,
		"旧版の形式": strings.ReplaceAll(want, `"state":"waiting"`, `"state":"missing"`),
	} {
		dir := t.TempDir()
		for name, body := range map[string]string{"state.json": body, "journal.jsonl": ""} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := startAt(t, dir, t0).dump(); got != want {
			t.Errorf("%s: got %s\nwant %s", name, got, want)
		}
	}
}

// 途絶・オフラインは温度で決まらない。直前の温度が高くても低くても、状態を変えずに復元する。
func TestSilentStatesLoadWithAnyTemperature(t *testing.T) {
	for _, silence := range []int64{missingAfterMs, offlineAfterMs} {
		for _, temp := range []float64{40, 69.9, 70, 85} {
			h := startAt(t, t.TempDir(), t0)
			mustReceive(t, h.Monitor, &temp)
			advance(h.Monitor, h.clock, silence)
			before := h.dump()
			h = h.restart(1_000)
			if got := h.dump(); got != before {
				t.Fatalf("%v℃: got %s\nwant %s", temp, got, before)
			}
			if err := h.Receive("D-01", nil); err != nil { // 復旧後は直前の温度で判定する
				t.Fatal(err)
			}
			wantState(t, h.Monitor, received(&temp))
		}
	}
}

// どのような内容でも、読み込みを拒否するか、panicせずに動作するかのどちらかになる。
func FuzzSnapshot(f *testing.F) {
	b, _ := json.Marshal(sampleState(f))
	f.Add(b)
	f.Add([]byte(`{"devices":[null]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		p := &persisted{}
		if json.Unmarshal(b, p) != nil || p.validate() != nil {
			return
		}
		m := newMonitor(p, &memStore{}, func() int64 { return t0 })
		if err := m.Receive("D-01", ptr(80)); err != nil {
			t.Fatal(err)
		}
		m.Tick()
		if _, err := m.SnapshotJSON(); err != nil {
			t.Fatal(err)
		}
		if err := m.p.validate(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSecondOpenIsRejected(t *testing.T) {
	t.Parallel()
	h := startAt(t, t.TempDir(), t0)
	mustReceive(t, h.Monitor, ptr(42))
	before := h.dump()
	// 別の書き方のパスでも、同じフォルダなら拒否する
	for _, dir := range []string{h.dir, filepath.Join(h.dir, "x", "..") + string(filepath.Separator)} {
		if _, _, err := openStore(dir); !errors.Is(err, errLocked) {
			t.Fatalf("%s: err = %v, want errLocked", dir, err)
		}
	}
	if got := h.restart(0).dump(); got != before {
		t.Fatalf("got %s\nwant %s", got, before)
	}
}

func TestCompactionAndCrashBeforeTruncate(t *testing.T) {
	h := startAt(t, t.TempDir(), t0)
	h.store.limit = 5
	journal := filepath.Join(h.dir, "journal.jsonl")
	for i := range 4 {
		mustReceive(t, h.Monitor, ptr(float64(40+i)))
	}
	old, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	mustReceive(t, h.Monitor, ptr(90)) // 5件目でまとめる
	if fi, err := os.Stat(journal); err != nil || fi.Size() != 0 {
		t.Fatalf("journal should be empty: %v %v", fi, err)
	}
	before := h.dump()
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	// スナップショット作成後、ジャーナルを空にする前に終了した状態を再現する。
	if err := os.WriteFile(journal, old, 0o600); err != nil {
		t.Fatal(err)
	}
	h = startAt(t, h.dir, t0)
	if got := h.dump(); got != before {
		t.Fatalf("entries were applied twice\n got %s\nwant %s", got, before)
	}
	mustReceive(t, h.Monitor, ptr(41))
	after := h.dump()
	if got := h.restart(0).dump(); got != after {
		t.Fatalf("got %s\nwant %s", got, after)
	}
}

func TestAppendFailureIsReported(t *testing.T) {
	h := startAt(t, t.TempDir(), t0)
	mustReceive(t, h.Monitor, ptr(42))
	before := h.dump()
	h.store.f.Close() // 実ファイルへの書き込みを失敗させる
	if err := h.Receive("D-01", ptr(90)); err == nil {
		t.Fatal("expected an error")
	}
	if got := h.dump(); got != before {
		t.Fatal("保存できなかった変更を反映してはいけない")
	}
	h.store.lock.Close()
	if got := startAt(t, h.dir, t0).dump(); got != before {
		t.Fatalf("got %s\nwant %s", got, before)
	}
}

// git は、利用者の設定に影響されない状態でGitを実行する。
func git(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, b)
	}
	return string(b)
}

// 保存先がどこにあっても、保存データはGitの追加対象にならず、ほかのファイルの扱いは変わらない。
func TestDataIsExcludedFromGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("gitがない")
	}
	own, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ ignore, dir, want string }{
		"別のリポジトリの中":        {"", "a/custom", "?? notes.txt\n"},
		"別のリポジトリの直下":       {"", ".", "?? notes.txt\n"},
		"このリポジトリの中":        {string(own), "custom", "?? .gitignore\n?? notes.txt\n"},
		"このリポジトリの直下":       {string(own), ".", "?? .gitignore\n?? notes.txt\n"},
		"親の設定で除外が取り消されている": {"!state.json\n!journal.jsonl\n!auth.json\n!lock\n", "custom", "?? .gitignore\n?? notes.txt\n"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			git(t, "init", "-q", repo)
			files := map[string]string{"notes.txt": "利用者のファイル"}
			if tc.ignore != "" {
				files[".gitignore"] = tc.ignore
			}
			for f, body := range files {
				if err := os.WriteFile(filepath.Join(repo, f), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h := startAt(t, filepath.Join(repo, tc.dir), t0)
			h.store.limit = 1 // state.json も作る
			testAuth(t, h.dir, time.Now)
			mustReceive(t, h.Monitor, ptr(40))
			for _, f := range []string{"state.json", "journal.jsonl", "auth.json", "lock"} {
				if _, err := os.Stat(filepath.Join(h.dir, f)); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range []string{"state.json.tmp", "state.json.bak", "journal.jsonl.bak", "auth.json.tmp"} {
				if err := os.WriteFile(filepath.Join(h.dir, f), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h.restart(0) // 2回目の起動でも変わらない
			if got := git(t, "-C", repo, "status", "--porcelain", "-uall"); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// captureLog は f の実行中のログを返す。
func captureLog(f func()) string {
	var out strings.Builder
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	f()
	return out.String()
}

func TestExistingGitignoreIsKept(t *testing.T) {
	own, err := os.ReadFile(".gitignore")
	if err != nil {
		t.Fatal(err)
	}
	for body, covered := range map[string]bool{
		string(own):                     true,
		strings.Join(gitExcludes, "\n"): true,
		"*.log\n":                       false,
		"*\n!*.json\n":                  false,
		" /state.json*\n /journal.jsonl*\n /auth.json*\n /lock\n": false,
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, ".gitignore")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		out := captureLog(func() { startAt(t, dir, t0) })
		if warned := strings.Contains(out, "除外されない可能性"); warned == covered {
			t.Errorf("%q: 警告 = %v", body, warned)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != body {
			t.Errorf("%q が変更された: %q %v", body, b, err)
		}
	}
}

// .gitignore を読めない場合も、警告して監視を続ける。
func TestUnusableGitignoreIsReported(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".gitignore"), 0o700); err != nil {
		t.Fatal(err)
	}
	out := captureLog(func() { mustReceive(t, startAt(t, dir, t0).Monitor, ptr(40)) })
	if !strings.Contains(out, "通常のファイルではない") {
		t.Errorf("警告がない: %q", out)
	}
}

// 「除外できている」という判定を、さまざまな書き方について実際のGitの動作と照合する。
// 除外されないのに警告しないことは許さない。逆（除外されるのに警告する）は、判断できない書き方だけに限る。
func TestExcludesDataAgreesWithGit(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("gitがない")
	}
	names := []string{"state.json", "journal.jsonl", "auth.json", "lock"}
	full := gitExcludes[:4]
	bodies := []string{"", "*", "/*", "**", "* ", " *", "*\t", "\t*", "#*", "\\*", "*\n!lock", "!lock\n*", "*\n !lock", "*\n#!lock", "*\n\\!lock",
		"\ufeff*", " \ufeff*", "*\r\n", "*\r\r\n", "*\r", "*/", "state.json*\njournal.jsonl*\nlock", "auth.json*\nlock"}
	// 3行のうち1行、またはすべての行に、前後の文字や改行の違いを加える
	for _, pre := range []string{"", " ", "  ", "\t", "/", "\ufeff", "\\", "#", "!", "\u3000", "\u00a0", "**/", "./"} {
		for _, post := range []string{"", " ", "  ", "\t", " \t", "\t ", "\r", "\r\r", " \r", "\\ ", "/", "\u3000", "\v", "\n!lock", "\n !lock", "\n!*.json\n*"} {
			for _, sep := range []string{"\n", "\r\n"} {
				all := make([]string, len(full))
				for i, p := range full {
					all[i] = pre + p + post
					one := append([]string{}, full...)
					one[i] = all[i]
					bodies = append(bodies, strings.Join(one, sep))
				}
				bodies = append(bodies, strings.Join(all, sep), strings.Join(all, sep)+sep)
			}
		}
	}
	repo := t.TempDir()
	git(t, "init", "-q", repo)
	for i, body := range bodies {
		dir := filepath.Join(repo, fmt.Sprint(i))
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range append(names, ".gitignore") {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	exposed := map[string]bool{}
	for line := range strings.Lines(git(t, "-C", repo, "ls-files", "--others", "--exclude-standard")) {
		if dir, name, _ := strings.Cut(strings.TrimSpace(line), "/"); name != ".gitignore" {
			exposed[dir] = true
		}
	}
	covered, cautious := 0, map[string]bool{}
	for i, body := range bodies {
		switch got, safe := excludesData(body), !exposed[fmt.Sprint(i)]; {
		case got && !safe:
			t.Errorf("Gitは除外しないのに警告しない: %q", body)
		case got:
			covered++
		case safe:
			cautious[body] = true
		}
	}
	t.Logf("%d通り: 除外 %d、除外されるのに警告 %d", len(bodies), covered, len(cautious))
	if covered == 0 || covered == len(bodies) {
		t.Error("照合になっていない")
	}
	for _, body := range []string{"*", "/*", "\ufeff*", "* ", "*\r\n", "!lock\n*", strings.Join(full, "\n"), strings.Join(full, " \r\n")} {
		if !excludesData(body) {
			t.Errorf("一般的な書き方で不要な警告が出る: %q", body)
		}
	}
}

func copyDir(t *testing.T, from string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "copy")
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	return to
}

// 停止中にフォルダ全体を控えておけば、その時点の状態に戻せる。戻す操作は元のデータにも控えにも影響しない。
func TestBackupAndRestore(t *testing.T) {
	h := startAt(t, t.TempDir(), t0)
	h.store.limit = 5 // state.json と journal.jsonl の両方に変更がある状態にする
	for i := range 6 {
		mustReceive(t, h.Monitor, ptr(float64(66+i)))
	}
	if err := h.SetMode("D-01", ModeDown); err != nil {
		t.Fatal(err)
	}
	advance(h.Monitor, h.clock, offlineAfterMs)
	saved := h.dump()
	if err := h.store.Close(); err != nil {
		t.Fatal(err)
	}
	backup := copyDir(t, h.dir)

	h = startAt(t, h.dir, h.clock.now())
	mustReceive(t, h.Monitor, ptr(30)) // 控えの後の変更
	current := h.dump()

	restored := startAt(t, copyDir(t, backup), h.clock.now())
	if got := restored.dump(); got != saved || got == current {
		t.Fatalf("控えの時点に戻らない\n got %s\nwant %s", got, saved)
	}
	mustReceive(t, restored.Monitor, ptr(45)) // 戻した後も監視と保存を続けられる
	after := restored.dump()
	if got := restored.restart(0).dump(); got != after {
		t.Fatalf("got %s\nwant %s", got, after)
	}
	if got := h.restart(0).dump(); got != current {
		t.Fatal("戻す操作で元のデータが変わった")
	}

	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(backup, name))
		if err != nil || len(b) == 0 {
			t.Fatalf("%s: %d バイト, %v", name, len(b), err)
		}
		return string(b)
	}
	state, journal := read("state.json"), read("journal.jsonl")
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"途切れたstate.json":   {map[string]string{"state.json": state[:len(state)-10], "journal.jsonl": journal}, "state.json"},
		"state.jsonの不足":    {map[string]string{"journal.jsonl": journal}, "連続していません"},
		"journal.jsonlの不足": {map[string]string{"state.json": state}, "journal.jsonl がありません"},
		"先頭の行の欠落":          {map[string]string{"state.json": state, "journal.jsonl": journal[strings.Index(journal, "\n")+1:]}, "連続していません"},
	} {
		t.Run(name, func(t *testing.T) { wantCorrupt(t, tc.files, tc.want) })
	}
}
